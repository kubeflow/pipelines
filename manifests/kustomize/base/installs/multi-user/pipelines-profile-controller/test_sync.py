import base64
import copy
import itertools
import json
import os
import runpy
import threading
from collections.abc import Iterator
from http.server import ThreadingHTTPServer
from pathlib import Path
from typing import Any
from unittest import mock

import pytest
import requests
import sync
import yaml
from botocore.exceptions import ClientError, ReadTimeoutError
from sync import get_settings_from_env, server_factory

KFP_VERSION = 'x.y.z'
NAMESPACE = 'myName'
PARENT = {
    'metadata': {
        'labels': {'pipelines.kubeflow.org/enabled': 'true'},
        'name': NAMESPACE,
    }
}
EXISTING_SECRET = {
    'apiVersion': 'v1',
    'kind': 'Secret',
    'metadata': {
        'name': 'mlpipeline-minio-artifact',
        'namespace': NAMESPACE,
    },
}
ENV_BASE = {'KFP_VERSION': KFP_VERSION, 'CONTROLLER_PORT': '0'}
ENV_IMAGES = {
    **ENV_BASE,
    'FRONTEND_IMAGE': 'frontend-image',
    'FRONTEND_TAG': 'somehash',
    'ARTIFACTS_PROXY_ENABLED': 'true',
}


@pytest.mark.parametrize('bundled', [False, True])
def test_botocore_import_initializes_clients(bundled):
    original_import = __import__
    awscli_imported = False
    botocore = mock.Mock()
    session = botocore.session.get_session.return_value
    session.create_client.side_effect = [
        mock.sentinel.s3,
        mock.sentinel.policy,
        mock.sentinel.iam,
    ]

    def import_package(name, *args, **kwargs):
        nonlocal awscli_imported
        if name == 'awscli':
            assert bundled, 'Standalone botocore must not require awscli'
            awscli_imported = True
            return mock.sentinel.awscli
        if name == 'botocore.session':
            if bundled and not awscli_imported:
                raise ModuleNotFoundError(
                    "No module named 'botocore'", name='botocore'
                )
            return botocore
        return original_import(name, *args, **kwargs)

    # The frontend fixtures provide botocore.session and config only.
    with (
        mock.patch.dict('sys.modules', {'botocore.client': None}),
        mock.patch('builtins.__import__', side_effect=import_package),
    ):
        loaded = runpy.run_path(sync.__file__, run_name='profile_import_test')

    assert awscli_imported is bundled
    assert loaded['s3'] is mock.sentinel.s3
    assert loaded['iam'] is mock.sentinel.iam
    policy_client_configuration = session.create_client.call_args_list[
        1
    ].kwargs['config']
    assert policy_client_configuration.connect_timeout == 1
    assert policy_client_configuration.read_timeout == 2
    assert policy_client_configuration.retries == {'total_max_attempts': 1}
    assert [call.args[0] for call in session.create_client.call_args_list] == [
        's3',
        's3',
        'iam',
    ]


@pytest.mark.parametrize('missing_module', ['urllib3', 'botocore.session'])
def test_botocore_import_preserves_other_missing_modules(missing_module):
    original_import = __import__
    error = ModuleNotFoundError(
        f"No module named '{missing_module}'", name=missing_module
    )

    def import_package(name, *args, **kwargs):
        if name == 'botocore.session':
            raise error
        assert name != 'awscli', 'An unrelated import error must not fall back'
        return original_import(name, *args, **kwargs)

    with mock.patch('builtins.__import__', side_effect=import_package):
        with pytest.raises(ModuleNotFoundError) as raised:
            runpy.run_path(sync.__file__, run_name='profile_import_test')
    assert raised.value is error


def observed_attachments(proxy_enabled=False, ready=False, ca=False):
    secrets = {
        f'{NAMESPACE}/mlpipeline-minio-artifact': EXISTING_SECRET,
    }
    if ready:
        secrets.update(
            {
                f'{NAMESPACE}/ml-pipeline-driver-agent-executor-plugin.service-account-token': {},
                f'{NAMESPACE}/default-editor.service-account-token': {},
            }
        )
    if ready and ca:
        secrets[f'{NAMESPACE}/{sync.DRIVER_AGENT_CA_SECRET_NAME}'] = {}
    return {
        'Secret.v1': secrets,
        'ConfigMap.v1': {'launcher': {}, 'repositories': {}} if ready else {},
        'Deployment.apps/v1': {'artifact': {}}
        if ready and proxy_enabled
        else {},
        'Service.v1': {'artifact': {}} if ready and proxy_enabled else {},
        'ServiceAccount.v1': {'driver-plugin': {}} if ready else {},
        'Role.rbac.authorization.k8s.io/v1': {},
        'RoleBinding.rbac.authorization.k8s.io/v1': {'driver-plugin': {}}
        if ready
        else {},
    }


@pytest.fixture
def iam_client(monkeypatch: pytest.MonkeyPatch) -> mock.Mock:
    client = mock.Mock()
    monkeypatch.setattr(sync, 'iam', client)
    monkeypatch.setattr(
        sync.session, 'create_client', mock.Mock(return_value=client)
    )
    return client


@pytest.fixture
def bucket_client(
    monkeypatch: pytest.MonkeyPatch, iam_client: mock.Mock
) -> mock.Mock:
    client = mock.Mock()
    client.get_bucket_policy.return_value = {'Policy': '{"Statement": []}'}
    monkeypatch.setattr(sync, 's3', client)
    monkeypatch.setattr(sync, 'policy_client', client)
    return client


@pytest.fixture
def start_sync_server(bucket_client):
    servers = []

    def start(**settings):
        server = server_factory(url='127.0.0.1', **settings)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        servers.append((server, thread))
        return server

    yield start
    for server, thread in servers:
        server.shutdown()
        thread.join()
        server.server_close()


@pytest.fixture
def sync_server(request, start_sync_server):
    with mock.patch.dict(os.environ, request.param, clear=True):
        return start_sync_server(**get_settings_from_env())


def post_sync(server, parent, attachments):
    host, port = server.server_address
    response = requests.post(
        f'http://{host}:{port}',
        json={'object': parent, 'attachments': attachments},
        timeout=5,
    )
    response.raise_for_status()
    return response.json()


def synchronize_profile_with_credentials(server, existing_secret):
    attachments = observed_attachments()
    if not existing_secret:
        attachments['Secret.v1'].clear()
    with mock.patch.object(sync, 'iam') as iam:
        iam.create_access_key.return_value = {
            'AccessKey': {'AccessKeyId': 'key', 'SecretAccessKey': 'secret'}
        }
        result = post_sync(server, PARENT, attachments)
        if existing_secret:
            iam.create_access_key.assert_not_called()
        else:
            iam.create_access_key.assert_called_once_with(UserName=NAMESPACE)
        return result


SEAWEEDFS_ENV = {
    **ENV_BASE,
    'AWS_ENDPOINT_URL': 'http://seaweedfs.kubeflow:8111',
}
KeyPage = dict[str, list[dict[str, str]]]


def profile_key(
    key: str, user: str = NAMESPACE, status: str = 'Active'
) -> dict[str, str]:
    return {'UserName': user, 'AccessKeyId': key, 'Status': status}


def key_page(*keys: dict[str, str]) -> KeyPage:
    return {'AccessKeyMetadata': list(keys)}


def profile_with_key(
    namespace: str = NAMESPACE,
) -> tuple[dict[str, Any], dict[str, Any]]:
    attachments = observed_attachments()
    secret = {
        **EXISTING_SECRET,
        'metadata': {**EXISTING_SECRET['metadata'], 'namespace': namespace},
        'data': {'accesskey': 'YWNjZXNz', 'secretkey': 'c2VjcmV0'},
    }
    attachments['Secret.v1'] = {
        f'{namespace}/mlpipeline-minio-artifact': secret
    }
    return attachments, secret


@pytest.fixture
def new_profile_attachments(
    bucket_client: mock.Mock,
    legacy_policy: dict[str, Any],
    iam_client: mock.Mock,
) -> dict[str, Any]:
    bucket_client.get_bucket_policy.return_value = {
        'Policy': json.dumps(legacy_policy)
    }
    iam_client.create_access_key.return_value = {
        'AccessKey': {'AccessKeyId': 'current', 'SecretAccessKey': 'value'}
    }
    attachments = observed_attachments()
    attachments['Secret.v1'].clear()
    return attachments


@pytest.mark.parametrize('sync_server', [SEAWEEDFS_ENV], indirect=True)
def test_bundled_admin_rejects_new_profile(
    sync_server: ThreadingHTTPServer,
    new_profile_attachments: dict[str, Any],
    iam_client: mock.Mock,
    bucket_client: mock.Mock,
) -> None:
    parent = {'metadata': {**PARENT['metadata'], 'name': 'kubeflow-admin'}}
    with pytest.raises(requests.HTTPError, match='400') as failure:
        post_sync(sync_server, parent, new_profile_attachments)
    assert 'kubeflow-admin' in failure.value.response.reason
    assert not iam_client.mock_calls
    assert not bucket_client.mock_calls


@pytest.mark.parametrize('sync_server', [SEAWEEDFS_ENV], indirect=True)
def test_bundled_admin_preserves_existing_secret_and_bootstrap_key(
    sync_server: ThreadingHTTPServer, iam_client: mock.Mock
) -> None:
    namespace = 'kubeflow-admin'
    parent = {'metadata': {**PARENT['metadata'], 'name': namespace}}
    attachments, secret = profile_with_key(namespace)
    iam_client.get_paginator.return_value.paginate.return_value = [
        key_page(
            profile_key('bootstrap', namespace),
            profile_key('access', namespace),
        )
    ]

    result = post_sync(sync_server, parent, attachments)
    assert secret in result['attachments']
    assert 'resyncAfterSeconds' not in result
    iam_client.delete_access_key.assert_not_called()
    assert not iam_client.mock_calls


@pytest.mark.parametrize(
    ('sync_server', 'namespace'),
    [
        (
            {**ENV_BASE, 'AWS_ENDPOINT_URL': 'https://iam.example.test'},
            'kubeflow-admin',
        ),
        (SEAWEEDFS_ENV, 'kubeflow-admin-team'),
    ],
    indirect=['sync_server'],
)
def test_bundled_admin_reservation_is_exact_and_store_specific(
    sync_server: ThreadingHTTPServer,
    namespace: str,
    new_profile_attachments: dict[str, Any],
    iam_client: mock.Mock,
) -> None:
    parent = {'metadata': {**PARENT['metadata'], 'name': namespace}}
    post_sync(sync_server, parent, new_profile_attachments)
    iam_client.create_access_key.assert_called_once_with(UserName=namespace)
    assert iam_client.put_user_policy.call_args.kwargs['UserName'] == namespace


@pytest.mark.parametrize(
    'sync_server',
    [
        ENV_BASE,
        {**SEAWEEDFS_ENV, 'OBJECT_STORE_HOST': 'external'},
        {**ENV_BASE, 'AWS_ENDPOINT_URL': 'https://seaweedfs.example.test:8111'},
        {**ENV_BASE, 'AWS_ENDPOINT_URL': 'http://seaweedfs.kubeflow:1234'},
        {
            **SEAWEEDFS_ENV,
            'S3_ENDPOINT_URL': 'https://storage.example.test:8333',
        },
        {**SEAWEEDFS_ENV, 'S3_ENDPOINT_URL': 'http://seaweedfs.kubeflow:1234'},
    ],
    indirect=True,
)
def test_profile_cleanup_skips_other_stores(
    sync_server: ThreadingHTTPServer, iam_client: mock.Mock
) -> None:
    attachments, secret = profile_with_key()
    result = post_sync(sync_server, PARENT, attachments)
    assert secret in result['attachments']
    sync.session.create_client.assert_not_called()
    assert not iam_client.mock_calls


@pytest.mark.parametrize('sync_server', [SEAWEEDFS_ENV], indirect=True)
def test_profile_recreation_retires_keys_after_observation(
    sync_server: ThreadingHTTPServer,
    new_profile_attachments: dict[str, Any],
    iam_client: mock.Mock,
) -> None:
    attachments = new_profile_attachments
    result = post_sync(sync_server, PARENT, attachments)
    assert 'resyncAfterSeconds' not in result
    iam_client.get_paginator.assert_not_called()
    iam_client.delete_access_key.assert_not_called()
    secret = next(
        item
        for item in result['attachments']
        if item['metadata']['name'] == 'mlpipeline-minio-artifact'
    )
    attachments['Secret.v1'][f'{NAMESPACE}/mlpipeline-minio-artifact'] = secret
    listing = iam_client.get_paginator.return_value.paginate
    current = key_page(profile_key('current'))
    listing.return_value = [
        key_page(profile_key('previous'), profile_key('other-key', 'other')),
        current,
    ]
    result = post_sync(sync_server, PARENT, attachments)
    assert secret in result['attachments']
    assert 'resyncAfterSeconds' not in result
    sync.session.create_client.assert_called_once_with(
        'iam',
        region_name='foobar',
        endpoint_url=SEAWEEDFS_ENV['AWS_ENDPOINT_URL'],
        config=sync.storage_config,
    )
    iam_client.get_paginator.assert_called_once_with('list_access_keys')
    listing.assert_called_once_with(UserName=NAMESPACE)
    iam_client.delete_access_key.assert_called_once_with(
        UserName=NAMESPACE, AccessKeyId='previous'
    )

    listing.return_value = [current]
    assert secret in post_sync(sync_server, PARENT, attachments)['attachments']
    iam_client.create_access_key.assert_called_once_with(UserName=NAMESPACE)
    iam_client.delete_access_key.assert_called_once()


@pytest.mark.parametrize('sync_server', [SEAWEEDFS_ENV], indirect=True)
def test_profile_cleanup_retries_without_changing_credentials(
    sync_server: ThreadingHTTPServer,
    iam_client: mock.Mock,
    capsys: pytest.CaptureFixture[str],
) -> None:
    attachments, secret = profile_with_key()
    listing = iam_client.get_paginator.return_value.paginate
    listing.return_value = [
        key_page(profile_key('access'), profile_key('previous'))
    ]
    error = {'Code': 'ServiceUnavailable', 'Message': 'private detail'}
    iam_client.delete_access_key.side_effect = [
        ClientError({'Error': error}, 'DeleteAccessKey'),
        None,
    ]
    result = post_sync(sync_server, PARENT, attachments)
    assert secret in result['attachments']
    assert result['resyncAfterSeconds'] > 0
    output = capsys.readouterr()
    assert 'private detail' not in output.err + output.out
    assert 'ServiceUnavailable' in output.err
    retry = post_sync(sync_server, PARENT, attachments)
    assert secret in retry['attachments']
    assert 'resyncAfterSeconds' not in retry
    assert (
        iam_client.delete_access_key.call_args_list
        == [mock.call(UserName=NAMESPACE, AccessKeyId='previous')] * 2
    )
    iam_client.create_access_key.assert_not_called()


@pytest.mark.parametrize('sync_server', [SEAWEEDFS_ENV], indirect=True)
def test_profile_retries_until_iam_confirms_the_observed_key(
    sync_server: ThreadingHTTPServer, iam_client: mock.Mock
) -> None:
    attachments, secret = profile_with_key()
    listing = iam_client.get_paginator.return_value.paginate
    old = profile_key('previous')
    current = profile_key('access')

    def incomplete_pages() -> Iterator[KeyPage]:
        yield key_page(old, current)
        raise ReadTimeoutError(endpoint_url=SEAWEEDFS_ENV['AWS_ENDPOINT_URL'])

    listing.side_effect = [
        incomplete_pages(),
        [{**key_page(old, current), 'IsTruncated': True}],
        [key_page(old)],
        [key_page(old, current, {'AccessKeyId': 'incomplete'})],
        [key_page(old, current)],
    ]
    for _ in range(4):
        result = post_sync(sync_server, PARENT, attachments)
        assert secret in result['attachments']
        assert result['resyncAfterSeconds'] == 60
        iam_client.delete_access_key.assert_not_called()
    result = post_sync(sync_server, PARENT, attachments)
    assert 'resyncAfterSeconds' not in result
    iam_client.delete_access_key.assert_called_once_with(
        UserName=NAMESPACE, AccessKeyId='previous'
    )
    iam_client.create_access_key.assert_not_called()


@pytest.mark.parametrize('sync_server', [SEAWEEDFS_ENV], indirect=True)
@pytest.mark.parametrize('field', ['accesskey', 'secretkey'])
@pytest.mark.parametrize(
    'invalid',
    [None, '', 'invalid base64'],
    ids=['missing', 'empty', 'malformed'],
)
def test_profile_retries_invalid_secret(
    sync_server: ThreadingHTTPServer,
    iam_client: mock.Mock,
    field: str,
    invalid: str | None,
) -> None:
    attachments, secret = profile_with_key()
    original = secret['data'].pop(field)
    if invalid is not None:
        secret['data'][field] = invalid

    result = post_sync(sync_server, PARENT, attachments)
    assert secret in result['attachments']
    assert result.get('resyncAfterSeconds') == 60
    assert not iam_client.mock_calls

    secret['data'][field] = original
    iam_client.get_paginator.return_value.paginate.return_value = [
        key_page(profile_key('access'), profile_key('previous'))
    ]
    retry = post_sync(sync_server, PARENT, attachments)
    assert secret in retry['attachments']
    assert 'resyncAfterSeconds' not in retry
    iam_client.create_access_key.assert_not_called()
    iam_client.delete_access_key.assert_called_once_with(
        UserName=NAMESPACE, AccessKeyId='previous'
    )


@pytest.mark.parametrize('sync_server', [SEAWEEDFS_ENV], indirect=True)
def test_cleanup_requires_an_active_key_for_the_same_profile(
    sync_server: ThreadingHTTPServer, iam_client: mock.Mock
) -> None:
    attachments, secret = profile_with_key()
    listing = iam_client.get_paginator.return_value.paginate
    for invalid in (
        profile_key('missing'),
        profile_key('access', status='Inactive'),
        profile_key('access', user='other'),
    ):
        listing.return_value = [key_page(invalid, profile_key('previous'))]
        result = post_sync(sync_server, PARENT, attachments)
        assert secret in result['attachments']
    assert listing.call_count == 3
    iam_client.delete_access_key.assert_not_called()

    secret['metadata'] = dict(
        secret['metadata'], deletionTimestamp='2026-01-01T00:00:00Z'
    )
    assert 'resyncAfterSeconds' not in post_sync(
        sync_server, PARENT, attachments
    )
    timestamp = secret['metadata'].pop('deletionTimestamp')
    terminating = {
        'metadata': {**PARENT['metadata'], 'deletionTimestamp': timestamp}
    }
    assert 'resyncAfterSeconds' not in post_sync(
        sync_server, terminating, attachments
    )
    assert listing.call_count == 3
    iam_client.create_access_key.assert_not_called()
    iam_client.delete_access_key.assert_not_called()


def assert_root_browse_statement(statement):
    assert statement == {
        'Sid': 'AllowEmptyPrefixDelimitedBrowse',
        'Effect': 'Allow',
        'Principal': '*',
        'Action': 's3:ListBucket',
        'Resource': 'arn:aws:s3:::mlpipeline',
        'Condition': {'StringEquals': {'s3:prefix': '', 's3:delimiter': '/'}},
    }


@pytest.fixture
def legacy_policy():
    fixture = Path(__file__).with_name('testdata') / '4.54-bucket-policy.json'
    return json.loads(fixture.read_text())


@pytest.mark.parametrize('sync_server', [ENV_BASE], indirect=True)
def test_existing_profile_upgrades_bucket_policy_once(
    sync_server, bucket_client, legacy_policy
):
    operator_rule = {
        'Sid': 'OperatorRead',
        'Effect': 'Allow',
        'Principal': '*',
        'Action': 's3:GetBucketLocation',
        'Resource': 'arn:aws:s3:::mlpipeline',
    }
    legacy_policy['Id'] = 'operator-policy'
    legacy_policy['Statement'].reverse()
    legacy_policy['Statement'].insert(0, operator_rule)
    bucket_client.get_bucket_policy.return_value = {
        'Policy': json.dumps(legacy_policy)
    }
    result = synchronize_profile_with_credentials(
        sync_server, existing_secret=True
    )
    assert EXISTING_SECRET in result['attachments']
    bucket_client.put_bucket_policy.assert_called_once()
    updated = json.loads(
        bucket_client.put_bucket_policy.call_args.kwargs['Policy']
    )
    assert_root_browse_statement(updated['Statement'][-1])
    assert {**updated, 'Statement': updated['Statement'][:-1]} == legacy_policy

    bucket_client.get_bucket_policy.return_value = {
        'Policy': json.dumps(updated)
    }
    synchronize_profile_with_credentials(sync_server, existing_secret=True)
    synchronize_profile_with_credentials(sync_server, existing_secret=False)
    bucket_client.put_bucket_policy.assert_called_once()


@pytest.mark.parametrize('sync_server', [ENV_BASE], indirect=True)
@pytest.mark.parametrize(
    'change', ['customized', 'missing', 'duplicate', 'collision', 'version']
)
def test_preserve_operator_changes_to_managed_rules(
    sync_server, bucket_client, legacy_policy, change
):
    statements = legacy_policy['Statement']
    if change == 'customized':
        statements[0]['Principal'] = {'AWS': 'operator'}
    elif change == 'missing':
        statements.pop(0)
    elif change == 'duplicate':
        statements.append(statements[0])
    elif change == 'collision':
        statements.append(
            {'Sid': 'AllowEmptyPrefixDelimitedBrowse', 'Effect': 'Deny'}
        )
    else:
        legacy_policy['Version'] = '2008-10-17'
    bucket_client.get_bucket_policy.return_value = {
        'Policy': json.dumps(legacy_policy)
    }
    result = synchronize_profile_with_credentials(
        sync_server, existing_secret=True
    )
    assert EXISTING_SECRET in result['attachments']
    bucket_client.put_bucket_policy.assert_not_called()


@pytest.mark.parametrize('sync_server', [ENV_BASE], indirect=True)
@pytest.mark.parametrize(
    'change',
    [
        'missing',
        'modified',
        's3:ListBucket',
        's3:ListBucketVersions',
        's3:ListBucketMultipartUploads',
        ['s3:GetBucketLocation', 's3:List*'],
    ],
)
def test_new_profile_requires_listing_isolation(
    sync_server, bucket_client, legacy_policy, change
):
    rules = legacy_policy['Statement']
    deny = next(rule for rule in rules if rule['Sid'] == 'DenyOtherDeepList')
    if change == 'missing':
        rules.remove(deny)
    elif change == 'modified':
        deny['Principal'] = {'AWS': 'operator'}
    else:
        rules.append(
            {
                'Effect': 'Allow',
                'Action': change,
                'Principal': '*',
                'Resource': deny['Resource'],
            }
        )
    bucket_client.get_bucket_policy.return_value = {
        'Policy': json.dumps(legacy_policy)
    }
    attachments = observed_attachments()
    attachments['Secret.v1'].clear()
    with mock.patch.object(sync, 'iam') as iam:
        iam.create_access_key.return_value = {
            'AccessKey': {'AccessKeyId': 'key', 'SecretAccessKey': 'secret'}
        }
        with pytest.raises(requests.HTTPError, match='503'):
            post_sync(sync_server, PARENT, attachments)
        iam.create_access_key.assert_not_called()
    bucket_client.put_bucket_policy.assert_not_called()


@pytest.mark.parametrize('sync_server', [ENV_BASE], indirect=True)
@pytest.mark.parametrize(
    'stored',
    ['{', '[]', '{"Statement": [null]}', '{"Statement": [{"Sid": []}]}'],
)
@pytest.mark.parametrize('existing_secret', [False, True])
def test_invalid_bucket_policy_preserves_existing_profiles(
    sync_server, bucket_client, stored, existing_secret
):
    bucket_client.get_bucket_policy.return_value = {'Policy': stored}
    attachments = observed_attachments()
    with mock.patch.object(sync, 'iam') as iam:
        if existing_secret:
            result = post_sync(sync_server, PARENT, attachments)
            assert EXISTING_SECRET in result['attachments']
            assert_profile_resources(result, expected_image=None)
        else:
            attachments['Secret.v1'].clear()
            with pytest.raises(requests.HTTPError, match='503'):
                post_sync(sync_server, PARENT, attachments)
        iam.create_access_key.assert_not_called()
    bucket_client.put_bucket_policy.assert_not_called()


@pytest.mark.parametrize('sync_server', [ENV_BASE], indirect=True)
def test_new_bucket_gets_delimited_root_policy(sync_server, bucket_client):
    bucket_client.get_bucket_policy.side_effect = ClientError(
        {'Error': {'Code': 'NoSuchBucketPolicy'}}, 'GetBucketPolicy'
    )
    synchronize_profile_with_credentials(sync_server, existing_secret=False)
    bucket_client.put_bucket_policy.assert_called_once()
    policy = json.loads(
        bucket_client.put_bucket_policy.call_args.kwargs['Policy']
    )
    statements = {rule['Sid']: rule for rule in policy['Statement']}
    assert set(statements) == {
        'AllowEmptyPrefixDelimitedBrowse',
        'AllowOwnDeepList',
        'AllowHeadBucket',
        'DenyOtherDeepList',
    }
    assert_root_browse_statement(statements['AllowEmptyPrefixDelimitedBrowse'])
    assert statements['DenyOtherDeepList']['Effect'] == 'Deny'


@pytest.mark.parametrize('sync_server', [ENV_BASE], indirect=True)
@pytest.mark.parametrize('operation', ['read', 'write'])
@pytest.mark.parametrize('existing_secret', [False, True])
@pytest.mark.parametrize(
    'error_name', ['ServiceUnavailable', 'ReadTimeoutError']
)
def test_profile_retries_when_bucket_policy_unavailable(
    error_name,
    sync_server,
    bucket_client,
    operation,
    existing_secret,
    legacy_policy,
    capsys,
):
    missing = ClientError(
        {'Error': {'Code': 'NoSuchBucketPolicy'}}, 'GetBucketPolicy'
    )
    unavailable = ClientError(
        {'Error': {'Code': 'ServiceUnavailable'}}, 'BucketPolicy'
    )
    if error_name == 'ReadTimeoutError':
        unavailable = ReadTimeoutError(endpoint_url='http://storage')
    stored = (
        {'Policy': json.dumps(legacy_policy)} if existing_secret else missing
    )
    bucket_client.get_bucket_policy.side_effect = [
        unavailable if operation == 'read' else stored,
        stored,
    ]
    if operation == 'write':
        bucket_client.put_bucket_policy.side_effect = [unavailable, None]
    attachments = observed_attachments()
    with mock.patch.object(sync, 'iam') as iam:
        if existing_secret:
            result = post_sync(sync_server, PARENT, attachments)
            assert EXISTING_SECRET in result['attachments']
            assert_profile_resources(result, expected_image=None)
        else:
            attachments['Secret.v1'].clear()
            with pytest.raises(requests.HTTPError, match='503') as failure:
                post_sync(sync_server, PARENT, attachments)
            assert error_name not in failure.value.response.text
        assert (
            f'{operation} bucket policy: {error_name}'
            in capsys.readouterr().err
        )
        iam.create_access_key.assert_not_called()
    bucket_client.reset_mock()
    result = synchronize_profile_with_credentials(sync_server, existing_secret)
    bucket_client.put_bucket_policy.assert_called_once()
    assert any(
        resource['metadata']['name'] == 'mlpipeline-minio-artifact'
        for resource in result['attachments']
    )


def assert_profile_resources(result, expected_image, ca_cert=None):
    resources = result['attachments']
    identities = {
        (item['kind'], item['metadata']['name']) for item in resources
    }
    expected = {
        ('Secret', 'mlpipeline-minio-artifact'),
        (
            'Secret',
            'ml-pipeline-driver-agent-executor-plugin.service-account-token',
        ),
        ('Secret', 'default-editor.service-account-token'),
        ('ConfigMap', 'kfp-launcher'),
        ('ConfigMap', 'artifact-repositories'),
        ('ServiceAccount', 'ml-pipeline-driver-agent-executor-plugin'),
        ('RoleBinding', 'ml-pipeline-driver-agent-executor-plugin-binding'),
    }
    if expected_image:
        expected.update(
            {
                ('Deployment', 'ml-pipeline-ui-artifact'),
                ('Service', 'ml-pipeline-ui-artifact'),
            }
        )
        deployment = next(
            item for item in resources if item['kind'] == 'Deployment'
        )
        assert (
            deployment['spec']['template']['spec']['containers'][0]['image']
            == expected_image
        )
    if ca_cert is not None:
        expected.add(('Secret', sync.DRIVER_AGENT_CA_SECRET_NAME))
        secret = next(
            item
            for item in resources
            if item['metadata']['name'] == sync.DRIVER_AGENT_CA_SECRET_NAME
        )
        assert secret['metadata']['namespace'] == NAMESPACE
        assert secret['data'] == {
            'ca.crt': base64.b64encode(ca_cert).decode('utf-8')
        }
    # No Python visualization Deployment, Service, or Istio resources are desired.
    assert identities == expected
    assert len(resources) == len(expected)


@pytest.mark.parametrize(
    'sync_server, expected_image',
    [
        (ENV_BASE, None),
        (
            {**ENV_BASE, 'ARTIFACTS_PROXY_ENABLED': 'true'},
            f'ghcr.io/kubeflow/kfp-frontend:{KFP_VERSION}',
        ),
        (
            {
                **ENV_BASE,
                'ARTIFACTS_PROXY_ENABLED': 'true',
                'FRONTEND_IMAGE': 'custom',
            },
            f'custom:{KFP_VERSION}',
        ),
        (ENV_IMAGES, 'frontend-image:somehash'),
        (
            {**ENV_IMAGES, 'DISABLE_ISTIO_SIDECAR': 'false'},
            'frontend-image:somehash',
        ),
    ],
    indirect=['sync_server'],
)
@pytest.mark.parametrize('ready', [False, True])
def test_sync_desires_profile_resources(sync_server, expected_image, ready):
    result = post_sync(
        sync_server, PARENT, observed_attachments(bool(expected_image), ready)
    )
    assert result['status'] == {'kubeflow-pipelines-ready': str(ready)}
    assert_profile_resources(result, expected_image)


def test_sync_server_with_direct_settings(start_sync_server):
    server = start_sync_server(
        frontend_image='direct-image',
        frontend_tag='direct-tag',
        disable_istio_sidecar=False,
        artifacts_proxy_enabled='true',
        artifact_retention_days=-1,
        controller_port=0,
    )
    result = post_sync(server, PARENT, observed_attachments(True, True))
    assert result['status'] == {'kubeflow-pipelines-ready': 'True'}
    assert_profile_resources(result, 'direct-image:direct-tag')


def start_ca_server(start_sync_server, ca_cert_path):
    return start_sync_server(
        frontend_image='image',
        frontend_tag='tag',
        disable_istio_sidecar=False,
        artifacts_proxy_enabled='false',
        artifact_retention_days=-1,
        controller_port=0,
        driver_agent_ca_cert_path=str(ca_cert_path),
    )


def test_sync_copies_driver_agent_ca_into_profile(start_sync_server, tmp_path):
    ca_cert_path = tmp_path / 'ca.crt'
    ca_cert_path.write_bytes(b'-----BEGIN CERTIFICATE-----\nfirst\n')
    server = start_ca_server(start_sync_server, ca_cert_path)

    result = post_sync(server, PARENT, observed_attachments(ready=True))
    # The copy is not observed yet, so the profile is not ready.
    assert result['status'] == {'kubeflow-pipelines-ready': 'False'}
    assert_profile_resources(result, None, ca_cert_path.read_bytes())

    result = post_sync(
        server, PARENT, observed_attachments(ready=True, ca=True)
    )
    assert result['status'] == {'kubeflow-pipelines-ready': 'True'}
    assert_profile_resources(result, None, ca_cert_path.read_bytes())

    # Rotation: the next sync carries the current CA without a restart.
    ca_cert_path.write_bytes(b'-----BEGIN CERTIFICATE-----\nrotated\n')
    result = post_sync(
        server, PARENT, observed_attachments(ready=True, ca=True)
    )
    assert_profile_resources(result, None, ca_cert_path.read_bytes())


def test_ca_rotation_reconciles_without_changing_other_secrets(
    start_sync_server, tmp_path
):
    controller = yaml.safe_load(
        Path(sync.__file__).with_name('decorator-controller.yaml').read_text()
    )
    secret_rules = [
        rule
        for rule in controller['spec']['attachments']
        if rule['resource'] == 'secrets'
    ]
    assert len(secret_rules) == 1
    assert secret_rules[0]['updateStrategy']['method'] == 'InPlace'

    ca_cert_path = tmp_path / 'ca.crt'
    ca_cert_path.write_bytes(b'original CA')
    server = start_ca_server(start_sync_server, ca_cert_path)
    result = post_sync(server, PARENT, observed_attachments(ready=True))
    observed = observed_attachments(ready=True)
    for resource in result['attachments']:
        if resource['kind'] == 'Secret':
            name = resource['metadata']['name']
            observed['Secret.v1'][f'{NAMESPACE}/{name}'] = resource
    # Token controllers and operators may populate or customize these Secrets.
    for secret in observed['Secret.v1'].values():
        if secret['metadata']['name'] != sync.DRIVER_AGENT_CA_SECRET_NAME:
            secret['data'] = {
                'token': 'existing-token',
                'ca.crt': 'existing-ca',
            }
            secret['metadata']['annotations'] = {'custom': 'preserve-me'}
    before = copy.deepcopy(observed)

    ca_cert_path.write_bytes(b'rotated CA')
    result = post_sync(server, PARENT, observed)
    assert_profile_resources(result, None, b'rotated CA')
    for secret in result['attachments']:
        if secret['kind'] != 'Secret':
            continue
        previous = before['Secret.v1'][
            f'{NAMESPACE}/{secret["metadata"]["name"]}'
        ]
        if secret['metadata']['name'] == sync.DRIVER_AGENT_CA_SECRET_NAME:
            assert secret['data'] != previous['data']
        else:
            assert secret == previous
    assert observed == before


# Read-only metadata that Metacontroller v4.16.2 reverts after merging
# (objectMetaSystemFields in pkg/controller/common/manage_children.go).
METACONTROLLER_SYSTEM_FIELDS = (
    'selfLink',
    'uid',
    'resourceVersion',
    'generation',
    'creationTimestamp',
    'deletionTimestamp',
    'deletionGracePeriodSeconds',
    'managedFields',
)


def metacontroller_merge(destination, last_applied, desired):
    """Port of dynamicapply.merge from Metacontroller v4.16.2: apply the diff
    from last_applied to desired onto destination.

    Secrets hold no lists, so lists take the desired value.
    """
    if isinstance(destination, dict):
        last_applied = last_applied or {}
        desired = desired or {}
        for key in last_applied:
            if key not in desired:
                destination.pop(key, None)
        for key, value in desired.items():
            destination[key] = metacontroller_merge(
                destination.get(key), last_applied.get(key), value
            )
        return destination
    return desired


def metacontroller_apply_update(observed, desired):
    """Port of common.ApplyUpdate from Metacontroller v4.16.2, which decides
    whether an InPlace attachment differs from the observed object."""
    desired = copy.deepcopy(desired)
    desired.get('metadata', {}).get('annotations', {}).pop(
        sync.LAST_APPLIED_ANNOTATION, None
    )
    last_applied = json.loads(
        observed['metadata']
        .get('annotations', {})
        .get(sync.LAST_APPLIED_ANNOTATION)
        or 'null'
    )
    merged = metacontroller_merge(
        copy.deepcopy(observed), last_applied, desired
    )
    for field in METACONTROLLER_SYSTEM_FIELDS:
        if field in observed['metadata']:
            merged['metadata'][field] = observed['metadata'][field]
        else:
            merged['metadata'].pop(field, None)
    merged['metadata'].setdefault('annotations', {})[
        sync.LAST_APPLIED_ANNOTATION
    ] = json.dumps(desired, sort_keys=True)
    return merged


def metacontroller_create(desired, resource_versions):
    """A Secret as the API server stores it after Metacontroller creates it:
    the last-applied annotation, the controller ownerReference, and the
    system metadata that observed attachments carry."""
    stored = copy.deepcopy(desired)
    stored['metadata'].setdefault('annotations', {})[
        sync.LAST_APPLIED_ANNOTATION
    ] = json.dumps(desired, sort_keys=True)
    stored['metadata']['ownerReferences'] = [
        {
            'apiVersion': 'v1',
            'kind': 'Namespace',
            'name': NAMESPACE,
            'uid': 'parent-uid',
            'controller': True,
            'blockOwnerDeletion': True,
        }
    ]
    stored['metadata'].update(
        {
            'uid': f'uid-{desired["metadata"]["name"]}',
            'creationTimestamp': '2026-10-14T00:00:00Z',
            'managedFields': [{'manager': 'metacontroller'}],
            'resourceVersion': str(next(resource_versions)),
        }
    )
    stored.setdefault('type', 'Opaque')
    return stored


def test_preserved_secrets_converge_under_in_place_updates(
    start_sync_server, tmp_path
):
    ca_cert_path = tmp_path / 'ca.crt'
    ca_cert_path.write_bytes(b'original CA')
    server = start_ca_server(start_sync_server, ca_cert_path)
    resource_versions = itertools.count(1)
    observed = observed_attachments(ready=True)
    observed['Secret.v1'] = {
        f'{NAMESPACE}/mlpipeline-minio-artifact': metacontroller_create(
            {
                **copy.deepcopy(EXISTING_SECRET),
                'data': {'accesskey': 'YWNjZXNz', 'secretkey': 'c2VjcmV0'},
            },
            resource_versions,
        ),
    }

    def reconcile():
        """One Metacontroller sync: create missing Secrets, apply the others
        in place, and count how many the API server had to write."""
        result = post_sync(server, PARENT, observed)
        writes = 0
        for desired in result['attachments']:
            if desired['kind'] != 'Secret':
                continue
            key = f'{NAMESPACE}/{desired["metadata"]["name"]}'
            assert not set(desired['metadata']) & (
                set(METACONTROLLER_SYSTEM_FIELDS) | {'ownerReferences'}
            ), key
            assert sync.LAST_APPLIED_ANNOTATION not in desired['metadata'].get(
                'annotations', {}
            ), key
            current = observed['Secret.v1'].get(key)
            if current is None:
                observed['Secret.v1'][key] = metacontroller_create(
                    desired, resource_versions
                )
                writes += 1
                continue
            updated = metacontroller_apply_update(current, desired)
            if updated != current:
                updated['metadata']['resourceVersion'] = str(
                    next(resource_versions)
                )
                observed['Secret.v1'][key] = updated
                writes += 1
        return writes

    # The first sync creates the CA and token Secrets and may adopt
    # server-defaulted fields of the pre-existing credentials once.
    assert reconcile() >= 3
    # The token controller then populates the service-account token Secrets.
    token_data = {
        'token': 'ZXhpc3Rpbmctand0',
        'ca.crt': 'Y2x1c3Rlci1jYQ==',
        'namespace': 'bXlOYW1l',
    }
    for secret in observed['Secret.v1'].values():
        if secret.get('type') == 'kubernetes.io/service-account-token':
            secret['data'] = dict(token_data)
            secret['metadata']['annotations'][
                'kubernetes.io/service-account.uid'
            ] = 'sa-uid'
            secret['metadata']['resourceVersion'] = str(next(resource_versions))
    assert reconcile() == 2
    for _ in range(8):
        assert reconcile() == 0, observed['Secret.v1']

    # Rotation rewrites only the CA copy, and the loop settles again.
    ca_cert_path.write_bytes(b'rotated CA')
    assert reconcile() == 1
    for _ in range(8):
        assert reconcile() == 0, observed['Secret.v1']

    secrets = observed['Secret.v1']
    assert secrets[f'{NAMESPACE}/{sync.DRIVER_AGENT_CA_SECRET_NAME}'][
        'data'
    ] == {'ca.crt': base64.b64encode(b'rotated CA').decode('utf-8')}
    assert secrets[f'{NAMESPACE}/mlpipeline-minio-artifact']['data'] == {
        'accesskey': 'YWNjZXNz',
        'secretkey': 'c2VjcmV0',
    }
    for name in (
        'default-editor.service-account-token',
        'ml-pipeline-driver-agent-executor-plugin.service-account-token',
    ):
        secret = secrets[f'{NAMESPACE}/{name}']
        assert secret['data'] == token_data
        assert (
            secret['metadata']['annotations'][
                'kubernetes.io/service-account.uid'
            ]
            == 'sa-uid'
        )
        assert secret['metadata']['ownerReferences'][0]['uid'] == 'parent-uid'


@pytest.mark.parametrize('state', ['missing', 'empty'])
def test_sync_without_driver_agent_ca_is_unchanged(
    start_sync_server, tmp_path, state
):
    ca_cert_path = tmp_path / 'ca.crt'
    if state == 'empty':
        ca_cert_path.write_bytes(b'')
    server = start_ca_server(start_sync_server, ca_cert_path)

    result = post_sync(server, PARENT, observed_attachments(ready=True))
    assert result['status'] == {'kubeflow-pipelines-ready': 'True'}
    assert_profile_resources(result, None)


def test_driver_agent_ca_cert_path_default_and_override():
    with mock.patch.dict(os.environ, ENV_BASE, clear=True):
        assert get_settings_from_env()['driver_agent_ca_cert_path'] == ''
    with mock.patch.dict(
        os.environ,
        {
            **ENV_BASE,
            'DRIVER_AGENT_CA_CERT_PATH': '/etc/kfp/driver-agent-ca/ca.crt',
        },
        clear=True,
    ):
        assert (
            get_settings_from_env()['driver_agent_ca_cert_path']
            == '/etc/kfp/driver-agent-ca/ca.crt'
        )
        assert (
            get_settings_from_env(driver_agent_ca_cert_path='')[
                'driver_agent_ca_cert_path'
            ]
            == ''
        )


def test_artifact_identity_is_sourced_from_installation_config() -> None:
    """Forward identity without introducing a deployment-level preview
    policy."""
    directory = Path(__file__).parent
    deployment = yaml.safe_load((directory / 'deployment.yaml').read_text())
    launcher = yaml.safe_load(
        (
            directory.parents[2] / 'pipeline' / 'kfp-launcher-configmap.yaml'
        ).read_text()
    )
    assert 'artifactPreviewsEnabled' not in launcher['data']
    environment = deployment['spec']['template']['spec']['containers'][0]['env']
    assert not any(
        item['name'] == 'ARTIFACT_PREVIEWS_ENABLED' for item in environment
    )
    identity = next(
        item for item in environment if item['name'] == 'USERID_HEADER'
    )
    assert identity['valueFrom']['configMapKeyRef'] == {
        'name': 'pipeline-install-config',
        'key': 'USERID_HEADER',
        'optional': True,
    }


def test_user_id_header_default_and_override() -> None:
    """Use the installation identity contract for generated artifact
    servers."""
    with mock.patch.dict(os.environ, ENV_BASE, clear=True):
        assert get_settings_from_env()['user_id_header'] is None
    with mock.patch.dict(
        os.environ, {**ENV_BASE, 'USERID_HEADER': 'x-company-user'}, clear=True
    ):
        assert get_settings_from_env()['user_id_header'] == 'x-company-user'
        assert (
            get_settings_from_env(user_id_header='x-override')['user_id_header']
            == 'x-override'
        )


@pytest.mark.parametrize('sync_server', [ENV_BASE], indirect=True)
def test_sync_server_without_pipeline_enabled(sync_server):
    assert post_sync(sync_server, {}, {}) == {'status': {}, 'attachments': []}


def test_http_base_url_default_and_override():
    with mock.patch.dict(os.environ, ENV_BASE, clear=True):
        assert get_settings_from_env()['http_base_url'] == ''

    with mock.patch.dict(
        os.environ,
        {
            'KFP_VERSION': KFP_VERSION,
            'HTTP_BASE_URL': 'https://artifacts.example.com/pipelines/',
        },
        clear=True,
    ):
        assert (
            get_settings_from_env()['http_base_url']
            == 'https://artifacts.example.com/pipelines/'
        )
        assert get_settings_from_env(http_base_url='')['http_base_url'] == ''
        assert (
            get_settings_from_env(
                http_base_url='https://other.example.com/prefix'
            )['http_base_url']
            == 'https://other.example.com/prefix'
        )


def test_allowed_gcs_universe_domains_default_and_override():
    with mock.patch.dict(os.environ, ENV_BASE, clear=True):
        assert (
            get_settings_from_env()['allowed_gcs_universe_domains']
            == 'googleapis.com'
        )
    with mock.patch.dict(
        os.environ,
        {
            **ENV_BASE,
            'ALLOWED_GCS_UNIVERSE_DOMAINS': 'googleapis.com,gdc.example',
        },
        clear=True,
    ):
        assert (
            get_settings_from_env()['allowed_gcs_universe_domains']
            == 'googleapis.com,gdc.example'
        )


@pytest.mark.parametrize(
    'sync_server',
    [
        {
            **ENV_IMAGES,
            'HTTP_BASE_URL': 'https://artifacts.example.com:9443/pipelines/',
            'ALLOWED_ARTIFACT_ENDPOINTS': 'https://objects.example.com:9443',
            'ALLOWED_ARTIFACT_REDIRECT_ORIGINS': 'https://cdn.example.com',
            'ALLOWED_GCS_UNIVERSE_DOMAINS': 'googleapis.com,gdc.example',
            'USERID_HEADER': 'x-company-user',
        }
    ],
    indirect=True,
)
def test_artifact_proxy_receives_allowed_endpoints(sync_server):
    result = post_sync(sync_server, PARENT, observed_attachments())
    deployment = next(
        item for item in result['attachments'] if item['kind'] == 'Deployment'
    )
    environment = deployment['spec']['template']['spec']['containers'][0]['env']
    assert {
        'name': 'HTTP_BASE_URL',
        'value': 'https://artifacts.example.com:9443/pipelines/',
    } in environment
    assert {
        'name': 'ALLOWED_ARTIFACT_ENDPOINTS',
        'value': 'https://objects.example.com:9443',
    } in environment
    assert {
        'name': 'ALLOWED_ARTIFACT_REDIRECT_ORIGINS',
        'value': 'https://cdn.example.com',
    } in environment
    assert {
        'name': 'ALLOWED_GCS_UNIVERSE_DOMAINS',
        'value': 'googleapis.com,gdc.example',
    } in environment
    assert {
        'name': 'KUBEFLOW_USERID_HEADER',
        'value': 'x-company-user',
    } in environment
    assert {
        'name': 'ARTIFACTS_RATE_LIMIT_DISABLED',
        'value': 'true',
    } in environment
    assert not any('METADATA' in variable['name'] for variable in environment)
    repositories = next(
        item
        for item in result['attachments']
        if item['metadata']['name'] == 'artifact-repositories'
    )
    archive = json.loads(repositories['data']['default-namespaced'])
    assert archive['archiveLogs'] is True
    assert archive['s3']['keyFormat'].startswith(
        f'private-artifacts/{NAMESPACE}/'
    )


def test_create_iam_client_uses_endpoint(monkeypatch):
    called = {}

    class DummySession:
        def create_client(
            self, service_name, region_name=None, endpoint_url=None
        ):
            called['service_name'] = service_name
            called['endpoint_url'] = endpoint_url
            return object()

    monkeypatch.setenv('AWS_ENDPOINT_URL', 'http://seaweedfs.kubeflow:8111')
    monkeypatch.setattr(sync, 'session', DummySession())
    sync.create_iam_client()
    assert called['service_name'] == 'iam'
    assert called['endpoint_url'] == 'http://seaweedfs.kubeflow:8111'


def start_minimal_server(start_sync_server):
    return start_sync_server(
        frontend_image='image',
        frontend_tag='tag',
        disable_istio_sidecar=False,
        artifacts_proxy_enabled='false',
        artifact_retention_days=-1,
        controller_port=0,
    )


def get_path(server, path, timeout=5):
    host, port = server.server_address
    return requests.get(f'http://{host}:{port}{path}', timeout=timeout)


def test_healthz_returns_ok(start_sync_server):
    response = get_path(start_minimal_server(start_sync_server), '/healthz')
    assert response.status_code == 200
    assert response.text == 'ok'


def test_get_unknown_path_returns_not_found(start_sync_server):
    response = get_path(start_minimal_server(start_sync_server), '/unknown')
    assert response.status_code == 404


def test_healthz_is_not_logged(start_sync_server, capsys):
    server = start_minimal_server(start_sync_server)
    assert get_path(server, '/healthz').status_code == 200
    assert get_path(server, '/unknown').status_code == 404
    logs = capsys.readouterr().err
    assert '/healthz' not in logs
    assert '/unknown' in logs


def test_post_to_healthz_path_is_logged(start_sync_server, capsys):
    server = start_minimal_server(start_sync_server)
    host, port = server.server_address
    with mock.patch.object(
        server.RequestHandlerClass,
        'sync',
        lambda handler, parent, attachments: {'status': {}, 'attachments': []},
    ):
        requests.post(
            f'http://{host}:{port}/healthz',
            json={'object': PARENT, 'attachments': {}},
            timeout=5,
        ).raise_for_status()
    assert '"POST /healthz' in capsys.readouterr().err


def test_healthz_responds_during_slow_sync(start_sync_server):
    server = start_minimal_server(start_sync_server)
    sync_started = threading.Event()
    release_sync = threading.Event()

    def slow_sync(handler, parent, attachments):
        sync_started.set()
        release_sync.wait(timeout=10)
        return {'status': {}, 'attachments': []}

    with mock.patch.object(server.RequestHandlerClass, 'sync', slow_sync):
        post = threading.Thread(
            target=post_sync, args=(server, PARENT, observed_attachments())
        )
        post.start()
        try:
            assert sync_started.wait(timeout=5)
            # A single-threaded server could not answer until the sync ends.
            assert get_path(server, '/healthz', timeout=2).status_code == 200
        finally:
            release_sync.set()
            post.join(timeout=10)
