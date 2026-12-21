import base64
import copy
import json
import os
from pathlib import Path
import socket
import ssl
import threading
from unittest import mock
from urllib.error import HTTPError

from botocore.exceptions import ClientError
from botocore.exceptions import ReadTimeoutError
import init_webhook_auth
import pytest
import requests
import sync
from sync import get_settings_from_env
from sync import server_factory

WEBHOOK_AUTH_TOKEN = 'test-webhook-token-with-at-least-32-characters'

PARENT = {
    "metadata": {
        "labels": {
            "pipelines.kubeflow.org/enabled": "true"
        },
        "name": "myName",
    }
}
EXISTING_SECRET = {
    "apiVersion": "v1",
    "kind": "Secret",
    "metadata": {
        "name": "mlpipeline-minio-artifact",
        "namespace": "myName"
    },
    "data": {
        "accesskey": "YWJj",
        "secretkey": "ZGVm"
    },
}
DATA_INCORRECT_ATTACHMENTS = {
    "object": PARENT,
    "attachments": {
        "Secret.v1": {
            "myName/mlpipeline-minio-artifact": EXISTING_SECRET
        },
        "ConfigMap.v1": {},
        "Deployment.apps/v1": {},
        "Service.v1": {},
    },
}
DATA_CORRECT_ATTACHMENTS = {
    "object": PARENT,
    "attachments": {
        "Secret.v1": {
            "myName/mlpipeline-minio-artifact": EXISTING_SECRET
        },
        "ConfigMap.v1": {
            name: {} for name in ("kfp-launcher", "artifact-repositories",
                                 "ml-pipeline-ui-configmap")
        },
        "Deployment.apps/v1": {
            "ml-pipeline-ui-artifact": {}
        },
        "Service.v1": {
            "ml-pipeline-ui-artifact": {}
        },
    },
}
ENV_KFP_VERSION_ONLY = {
    "KFP_VERSION": "x.y.z",
    "CONTROLLER_PORT": "0",
    "ARTIFACTS_PROXY_ENABLED": "true",
}
ENV_IMAGES_NO_TAGS = dict(ENV_KFP_VERSION_ONLY, FRONTEND_IMAGE="frontend-image")
ENV_IMAGES_WITH_TAGS = dict(ENV_IMAGES_NO_TAGS, FRONTEND_TAG="somehash")
ENV_ARTIFACT_PROXY_WITH_ALLOWED_ENDPOINTS = dict(
    ENV_KFP_VERSION_ONLY,
    ALLOWED_ARTIFACT_ENDPOINTS="https://objects.example.com:9443",
    HTTP_BASE_URL="https://artifacts.example.com:9443/pipelines/",
)


@pytest.fixture
def sync_server(request, start_sync_server):
    with mock.patch.dict(os.environ, request.param):
        server = start_sync_server(**get_settings_from_env())
        yield server, request.param


@pytest.mark.parametrize(
    "sync_server,data,expected_ready,expected_image",
    [
        (ENV_KFP_VERSION_ONLY, DATA_INCORRECT_ATTACHMENTS, "False",
         "ghcr.io/kubeflow/kfp-frontend:x.y.z"),
        (ENV_IMAGES_NO_TAGS, DATA_INCORRECT_ATTACHMENTS, "False",
         "frontend-image:x.y.z"),
        (ENV_IMAGES_WITH_TAGS, DATA_INCORRECT_ATTACHMENTS, "False",
         "frontend-image:somehash"),
        (ENV_IMAGES_WITH_TAGS, DATA_CORRECT_ATTACHMENTS, "True",
         "frontend-image:somehash"),
    ],
    indirect=["sync_server"],
)
def test_sync_server_with_pipeline_enabled(sync_server, data, expected_ready,
                                           expected_image):
    server, _ = sync_server
    result = post_sync(server, data["object"], data["attachments"])
    assert result["status"] == {"kubeflow-pipelines-ready": expected_ready}
    deployment = next(
        item for item in result["attachments"] if item["kind"] == "Deployment")
    assert deployment["spec"]["template"]["spec"]["containers"][0][
        "image"] == expected_image
    assert EXISTING_SECRET in result["attachments"]


def test_sync_server_with_direct_passing_of_settings(start_sync_server):
    server = start_sync_server(
        frontend_image="direct-frontend",
        frontend_tag="direct-tag",
        controller_port=0,
        disable_istio_sidecar=True,
        artifacts_proxy_enabled="true",
        artifact_retention_days="30",
    )
    result = post_sync(server, DATA_CORRECT_ATTACHMENTS["object"],
                       DATA_CORRECT_ATTACHMENTS["attachments"])
    assert result["status"] == {"kubeflow-pipelines-ready": "True"}
    deployment = next(
        item for item in result["attachments"] if item["kind"] == "Deployment")
    template = deployment["spec"]["template"]
    assert template["spec"]["containers"][0][
        "image"] == "direct-frontend:direct-tag"
    assert template["metadata"]["annotations"][
        "sidecar.istio.io/inject"] == "false"


def test_sync_server_without_pipeline_enabled(start_sync_server):
    server = start_minimal_server(start_sync_server)
    assert post_sync(server, {}, {}) == {"status": {}, "attachments": []}


def test_sync_server_without_artifact_proxy(start_sync_server):
    server = start_minimal_server(start_sync_server)
    attachments = dict(DATA_CORRECT_ATTACHMENTS["attachments"], **{
        "Deployment.apps/v1": {},
        "Service.v1": {}
    })
    result = post_sync(server, PARENT, attachments)
    assert result["status"] == {"kubeflow-pipelines-ready": "True"}
    assert not any(item["kind"] in ("Deployment", "Service")
                   for item in result["attachments"])


@pytest.mark.parametrize(
    "sync_server",
    [ENV_ARTIFACT_PROXY_WITH_ALLOWED_ENDPOINTS],
    indirect=True,
)
def test_artifact_proxy_receives_allowed_endpoints(sync_server):
    server, _ = sync_server
    url = f"http://{server.server_address[0]}:{str(server.server_address[1])}"
    existing_secret = {
        'apiVersion': 'v1',
        'kind': 'Secret',
        'metadata': {
            'name': 'mlpipeline-minio-artifact',
            'namespace': 'myName',
        },
    }
    response = requests.post(
        url + '/sync',
        json={
            'object': DATA_CORRECT_ATTACHMENTS['object'],
            'attachments': {
                'Secret.v1': {
                    'myName/mlpipeline-minio-artifact': existing_secret
                },
                'ConfigMap.v1': {},
                'Deployment.apps/v1': {},
                'Service.v1': {},
            },
        },
        headers={'Authorization': f'Bearer {WEBHOOK_AUTH_TOKEN}'})
    results = json.loads(response.text)
    artifact_deployment = next(
        child for child in results['attachments']
        if child.get('kind') == 'Deployment' and
        child.get('metadata', {}).get('name') == 'ml-pipeline-ui-artifact')
    container_env = artifact_deployment['spec']['template']['spec'][
        'containers'][0]['env']

    assert {
        'name': 'HTTP_BASE_URL',
        'value': 'https://artifacts.example.com:9443/pipelines/',
    } in container_env

    assert {
        'name': 'ALLOWED_ARTIFACT_ENDPOINTS',
        'value': 'https://objects.example.com:9443',
    } in container_env

    assert {
        'name': 'ARTIFACTS_RATE_LIMIT_DISABLED',
        'value': 'true',
    } in container_env


def test_create_iam_client_uses_endpoint(monkeypatch):
    called = {}

    class DummySession:

        def create_client(self,
                          service_name,
                          region_name=None,
                          endpoint_url=None):
            called["service_name"] = service_name
            called["endpoint_url"] = endpoint_url
            return object()

    monkeypatch.setenv("AWS_ENDPOINT_URL", "http://seaweedfs.kubeflow:8111")
    monkeypatch.setattr(sync, "session", DummySession())

    sync.create_iam_client()

    assert called["service_name"] == "iam"
    assert called["endpoint_url"] == "http://seaweedfs.kubeflow:8111"


def observed_attachments():
    return {}


def post_sync(server, parent, attachments):
    host, port = server.server_address
    response = requests.post(
        f"http://{host}:{port}/sync",
        json={
            "object": parent,
            "attachments": attachments
        },
        headers={'Authorization': f'Bearer {WEBHOOK_AUTH_TOKEN}'},
        timeout=5,
    )
    response.raise_for_status()
    return response.json()


@pytest.fixture
def bucket_client(monkeypatch):
    client = mock.Mock()
    client.get_bucket_policy.return_value = {'Policy': '{"Statement": []}'}
    monkeypatch.setattr(sync, 's3', client)
    monkeypatch.setattr(sync, 'policy_client', client, raising=False)
    return client


@pytest.fixture
def start_sync_server(bucket_client):
    servers = []

    def start(**settings):
        with mock.patch.dict(os.environ,
                             {'WEBHOOK_AUTH_TOKEN': WEBHOOK_AUTH_TOKEN}):
            server = server_factory(url="127.0.0.1", **settings)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        servers.append((server, thread))
        return server

    yield start
    for server, thread in servers:
        server.shutdown()
        thread.join()
        server.server_close()


def start_minimal_server(start_sync_server, **extra_settings):
    return start_sync_server(
        frontend_image="image",
        frontend_tag="tag",
        disable_istio_sidecar=False,
        artifacts_proxy_enabled="false",
        artifact_retention_days=-1,
        controller_port=0,
        **extra_settings,
    )


def get_path(server, path, timeout=5):
    host, port = server.server_address
    return requests.get(f"http://{host}:{port}{path}", timeout=timeout)


def test_healthz_returns_ok(start_sync_server):
    response = get_path(start_minimal_server(start_sync_server), "/healthz")
    assert response.status_code == 200
    assert response.text == "ok"


def test_get_unknown_path_returns_not_found(start_sync_server):
    response = get_path(start_minimal_server(start_sync_server), "/unknown")
    assert response.status_code == 404


def test_healthz_is_not_logged(start_sync_server, capsys):
    server = start_minimal_server(start_sync_server)
    assert get_path(server, "/healthz").status_code == 200
    assert get_path(server, "/unknown").status_code == 404
    logs = capsys.readouterr().err
    assert "/healthz" not in logs
    assert "/unknown" in logs


def test_post_to_healthz_path_is_logged(start_sync_server, capsys):
    server = start_minimal_server(start_sync_server)
    host, port = server.server_address
    with mock.patch.object(
            server.RequestHandlerClass, "sync",
            lambda handler, parent, attachments: {
                "status": {},
                "attachments": []
            }):
        response = requests.post(
            f"http://{host}:{port}/healthz",
            json={
                "object": PARENT,
                "attachments": {}
            },
            headers={'Authorization': f'Bearer {WEBHOOK_AUTH_TOKEN}'},
            timeout=5)
        assert response.status_code == 404
    assert '"POST /healthz' in capsys.readouterr().err


def test_webhook_rejects_forged_requests_before_sync(start_sync_server):
    server = start_minimal_server(start_sync_server)
    host, port = server.server_address
    body = {'object': PARENT, 'attachments': observed_attachments()}
    with mock.patch.object(server.RequestHandlerClass, 'sync') as sync_call:
        for headers in ({}, {'Authorization': 'Bearer wrong-token'}):
            response = requests.post(
                f'http://{host}:{port}/sync',
                json=body,
                headers=headers,
                timeout=5)
            assert response.status_code == 403
        assert sync_call.call_count == 0


def test_webhook_rejects_missing_auth_configuration(monkeypatch):
    monkeypatch.delenv('WEBHOOK_AUTH_TOKEN', raising=False)
    with pytest.raises(ValueError, match='WEBHOOK_AUTH_TOKEN'):
        server_factory(
            frontend_image='image',
            frontend_tag='tag',
            disable_istio_sidecar=False,
            artifacts_proxy_enabled='false',
            artifact_retention_days=-1,
            controller_port=0)


def test_webhook_secret_initializer_preserves_existing_key(tmp_path):
    encoded = base64.b64encode(
        WEBHOOK_AUTH_TOKEN.encode('ascii')).decode('ascii')
    secret = {
        'metadata': {
            'resourceVersion': '5'
        },
        'data': {
            'token': encoded,
            'tls.crt': 'cert',
            'tls.key': 'key',
            'ca.crt': 'cert'
        }
    }
    request = mock.Mock(return_value=secret)

    init_webhook_auth.initialize_webhook_secret(request, 'test-install',
                                                tmp_path)

    request.assert_called_once_with('GET', None)
    assert secret['data']['token'] == encoded


def test_token_only_upgrade_adds_verified_tls(tmp_path, start_sync_server):
    encoded = base64.b64encode(WEBHOOK_AUTH_TOKEN.encode()).decode()
    secret = {'metadata': {'resourceVersion': '7'}, 'data': {'token': encoded}}
    request = mock.Mock(return_value=secret)
    data = init_webhook_auth.initialize_webhook_secret(request, 'my-install',
                                                       tmp_path)
    assert request.call_args.args[0] == 'PUT'
    assert data['token'] == encoded
    for name in ('tls.crt', 'tls.key', 'ca.crt'):
        (tmp_path / name).write_bytes(
            base64.b64decode(data[name], validate=True))
    server_context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    server_context.load_cert_chain(tmp_path / 'tls.crt', tmp_path / 'tls.key')
    server = start_minimal_server(start_sync_server, tls_context=server_context)
    _, port = server.server_address
    url = f'https://127.0.0.1:{port}'
    pinned = str(tmp_path / 'ca.crt')
    client_context = ssl.create_default_context(cafile=pinned)
    for hostname in ('kubeflow-pipelines-profile-controller.my-install',
                     'wrong.invalid'):
        with socket.create_connection(('127.0.0.1', port), timeout=5) as raw:
            if hostname == 'wrong.invalid':
                with pytest.raises(ssl.SSLCertVerificationError):
                    client_context.wrap_socket(raw, server_hostname=hostname)
            else:
                with client_context.wrap_socket(raw, server_hostname=hostname):
                    pass
    with socket.create_connection(('127.0.0.1', port), timeout=5):
        # An idle peer must not hold up other TLS handshakes or probes.
        assert requests.get(
            url + '/healthz', verify=pinned, timeout=2).text == 'ok'
    with pytest.raises(requests.exceptions.SSLError):
        requests.get(url + '/healthz', timeout=5)
    with mock.patch.object(
            server.RequestHandlerClass, 'sync', return_value={}) as sync_call:
        with pytest.raises(requests.exceptions.ConnectionError):
            requests.get(f'http://127.0.0.1:{port}/healthz', timeout=5)
        assert requests.post(
            url + '/sync', verify=pinned, timeout=5).status_code == 403
        sync_call.assert_not_called()
        response = requests.post(
            url + '/sync',
            json={
                'object': PARENT,
                'attachments': {}
            },
            headers={'Authorization': f'Bearer {WEBHOOK_AUTH_TOKEN}'},
            verify=pinned,
            timeout=5,
        )
        assert response.status_code == 200
        sync_call.assert_called_once()


def test_webhook_secret_initializer_fills_stub_without_erasing_data(tmp_path):
    secret = {
        'metadata': {
            'resourceVersion': '5',
            'labels': {
                'preserve': 'yes'
            }
        },
        'data': {
            'other': 'value'
        },
    }
    writes = []

    def request(method, body):
        if method == 'GET':
            return secret
        writes.append(copy.deepcopy(body))

    init_webhook_auth.initialize_webhook_secret(request, 'test-install',
                                                tmp_path)

    assert len(writes) == 1
    assert writes[0]['metadata'] == secret['metadata']
    assert writes[0]['data']['other'] == 'value'
    token = base64.b64decode(writes[0]['data']['token']).decode('ascii')
    assert len(token) >= 32


def test_webhook_secret_initializer_rejects_invalid_existing_key(tmp_path):
    request = mock.Mock(
        return_value={
            'metadata': {
                'resourceVersion': '5'
            },
            'data': {
                'token': base64.b64encode(b'short').decode('ascii')
            },
        })
    with pytest.raises(ValueError, match='invalid existing webhook token'):
        init_webhook_auth.initialize_webhook_secret(request, 'test-install',
                                                    tmp_path)
    request.assert_called_once_with('GET', None)


def test_webhook_secret_initializer_uses_winner_after_conflict(tmp_path):
    encoded = base64.b64encode(
        WEBHOOK_AUTH_TOKEN.encode('ascii')).decode('ascii')
    calls = []

    def request(method, body):
        calls.append(method)
        if calls == ['GET']:
            return {'metadata': {'resourceVersion': '5'}}
        if calls == ['GET', 'PUT']:
            raise HTTPError(None, 409, 'conflict', None, None)
        return {
            'metadata': {
                'resourceVersion': '6'
            },
            'data': {
                'token': encoded,
                'tls.crt': 'cert',
                'tls.key': 'key',
                'ca.crt': 'cert'
            },
        }

    init_webhook_auth.initialize_webhook_secret(
        request, 'test-install', tmp_path, wait=lambda _: None)

    assert calls == ['GET', 'PUT', 'GET']


def test_healthz_responds_during_slow_sync(start_sync_server):
    server = start_minimal_server(start_sync_server)
    sync_started = threading.Event()
    release_sync = threading.Event()

    def slow_sync(handler, parent, attachments):
        sync_started.set()
        release_sync.wait(timeout=10)
        return {"status": {}, "attachments": []}

    with mock.patch.object(server.RequestHandlerClass, "sync", slow_sync):
        post = threading.Thread(
            target=post_sync, args=(server, PARENT, observed_attachments()))
        post.start()
        try:
            assert sync_started.wait(timeout=5)
            # A single-threaded server could not answer until the sync ends.
            assert get_path(server, "/healthz", timeout=2).status_code == 200
        finally:
            release_sync.set()
            post.join(timeout=10)


def test_import_supports_awscli_botocore_alias(monkeypatch):
    import builtins
    import runpy
    import types

    original_import = builtins.__import__
    alias_registered = False

    def import_with_bundled_botocore(name, *args, **kwargs):
        nonlocal alias_registered
        if name == 'botocore.session' and not alias_registered:
            raise ModuleNotFoundError(
                "No module named 'botocore'", name='botocore')
        if name == 'awscli':
            alias_registered = True
            return types.ModuleType('awscli')
        return original_import(name, *args, **kwargs)

    monkeypatch.setattr(builtins, '__import__', import_with_bundled_botocore)
    with mock.patch.object(sync.botocore.session, 'get_session') as get_session:
        loaded = runpy.run_path(sync.__file__)
    assert alias_registered
    assert loaded['session'] is get_session.return_value
    assert get_session.return_value.create_client.call_args_list[0].args == (
        's3',)


def test_import_does_not_hide_broken_botocore_dependency(monkeypatch):
    import builtins
    import runpy

    original_import = builtins.__import__

    def import_with_broken_dependency(name, *args, **kwargs):
        if name == 'botocore.session':
            raise ModuleNotFoundError(
                "Missing dependency", name='botocore.missing')
        if name == 'awscli':
            pytest.fail(
                'An internal botocore import failure must not trigger fallback')
        return original_import(name, *args, **kwargs)

    monkeypatch.setattr(builtins, '__import__', import_with_broken_dependency)
    with pytest.raises(ModuleNotFoundError, match='Missing dependency'):
        runpy.run_path(sync.__file__)


@pytest.fixture
def policy_server(start_sync_server):
    return start_minimal_server(start_sync_server)


def synchronize_profile_with_credentials(server, existing_secret):
    attachments = copy.deepcopy(DATA_CORRECT_ATTACHMENTS["attachments"])
    if not existing_secret:
        attachments['Secret.v1'].clear()
    with mock.patch.object(sync, 'iam') as iam:
        iam.create_access_key.return_value = {
            'AccessKey': {
                'AccessKeyId': 'key',
                'SecretAccessKey': 'secret'
            }
        }
        result = post_sync(server, PARENT, attachments)
        if existing_secret:
            iam.create_access_key.assert_not_called()
        else:
            iam.create_access_key.assert_called_once_with(
                UserName=PARENT["metadata"]["name"])
        return result


def assert_root_browse_statement(statement):
    assert statement == {
        'Sid': 'AllowEmptyPrefixDelimitedBrowse',
        'Effect': 'Allow',
        'Principal': '*',
        'Action': 's3:ListBucket',
        'Resource': 'arn:aws:s3:::mlpipeline',
        'Condition': {
            'StringEquals': {
                's3:prefix': '',
                's3:delimiter': '/'
            }
        },
    }


@pytest.fixture
def legacy_policy():
    fixture = Path(__file__).with_name('testdata') / '4.54-bucket-policy.json'
    return json.loads(fixture.read_text())


def test_existing_profile_upgrades_bucket_policy_once(policy_server,
                                                      bucket_client,
                                                      legacy_policy):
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
        policy_server, existing_secret=True)
    assert EXISTING_SECRET in result['attachments']
    bucket_client.put_bucket_policy.assert_called_once()
    updated = json.loads(
        bucket_client.put_bucket_policy.call_args.kwargs['Policy'])
    assert_root_browse_statement(updated['Statement'][-1])
    assert {**updated, 'Statement': updated['Statement'][:-1]} == legacy_policy

    bucket_client.get_bucket_policy.return_value = {
        'Policy': json.dumps(updated)
    }
    synchronize_profile_with_credentials(policy_server, existing_secret=True)
    synchronize_profile_with_credentials(policy_server, existing_secret=False)
    bucket_client.put_bucket_policy.assert_called_once()


@pytest.mark.parametrize(
    'change', ['customized', 'missing', 'duplicate', 'collision', 'version'])
def test_preserve_operator_changes_to_managed_rules(policy_server,
                                                    bucket_client,
                                                    legacy_policy, change):
    statements = legacy_policy['Statement']
    if change == 'customized':
        statements[0]['Principal'] = {'AWS': 'operator'}
    elif change == 'missing':
        statements.pop(0)
    elif change == 'duplicate':
        statements.append(statements[0])
    elif change == 'collision':
        statements.append({
            'Sid': 'AllowEmptyPrefixDelimitedBrowse',
            'Effect': 'Deny'
        })
    else:
        legacy_policy['Version'] = '2008-10-17'
    bucket_client.get_bucket_policy.return_value = {
        'Policy': json.dumps(legacy_policy)
    }
    result = synchronize_profile_with_credentials(
        policy_server, existing_secret=True)
    assert EXISTING_SECRET in result['attachments']
    bucket_client.put_bucket_policy.assert_not_called()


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
def test_new_profile_requires_listing_isolation(policy_server, bucket_client,
                                                legacy_policy, change):
    rules = legacy_policy['Statement']
    deny = next(rule for rule in rules if rule['Sid'] == 'DenyOtherDeepList')
    if change == 'missing':
        rules.remove(deny)
    elif change == 'modified':
        deny['Principal'] = {'AWS': 'operator'}
    else:
        rules.append({
            'Effect': 'Allow',
            'Action': change,
            'Principal': '*',
            'Resource': deny['Resource'],
        })
    bucket_client.get_bucket_policy.return_value = {
        'Policy': json.dumps(legacy_policy)
    }
    attachments = copy.deepcopy(DATA_CORRECT_ATTACHMENTS["attachments"])
    attachments['Secret.v1'].clear()
    with mock.patch.object(sync, 'iam') as iam:
        iam.create_access_key.return_value = {
            'AccessKey': {
                'AccessKeyId': 'key',
                'SecretAccessKey': 'secret'
            }
        }
        with pytest.raises(requests.HTTPError, match='503'):
            post_sync(policy_server, PARENT, attachments)
        iam.create_access_key.assert_not_called()
    bucket_client.put_bucket_policy.assert_not_called()


@pytest.mark.parametrize(
    'stored',
    ['{', '[]', '{"Statement": [null]}', '{"Statement": [{"Sid": []}]}'],
)
@pytest.mark.parametrize('existing_secret', [False, True])
def test_invalid_bucket_policy_preserves_existing_profiles(
        policy_server, bucket_client, stored, existing_secret):
    bucket_client.get_bucket_policy.return_value = {'Policy': stored}
    attachments = copy.deepcopy(DATA_CORRECT_ATTACHMENTS["attachments"])
    with mock.patch.object(sync, 'iam') as iam:
        if existing_secret:
            result = post_sync(policy_server, PARENT, attachments)
            assert EXISTING_SECRET in result['attachments']
            assert any(
                item["kind"] == "ConfigMap" for item in result["attachments"])
        else:
            attachments['Secret.v1'].clear()
            with pytest.raises(requests.HTTPError, match='503'):
                post_sync(policy_server, PARENT, attachments)
        iam.create_access_key.assert_not_called()
    bucket_client.put_bucket_policy.assert_not_called()


def test_new_bucket_gets_delimited_root_policy(policy_server, bucket_client):
    bucket_client.get_bucket_policy.side_effect = ClientError(
        {'Error': {
            'Code': 'NoSuchBucketPolicy'
        }}, 'GetBucketPolicy')
    synchronize_profile_with_credentials(policy_server, existing_secret=False)
    bucket_client.put_bucket_policy.assert_called_once()
    policy = json.loads(
        bucket_client.put_bucket_policy.call_args.kwargs['Policy'])
    statements = {rule['Sid']: rule for rule in policy['Statement']}
    assert set(statements) == {
        'AllowEmptyPrefixDelimitedBrowse',
        'AllowOwnDeepList',
        'AllowHeadBucket',
        'DenyOtherDeepList',
    }
    assert_root_browse_statement(statements['AllowEmptyPrefixDelimitedBrowse'])
    assert statements['DenyOtherDeepList']['Effect'] == 'Deny'


@pytest.mark.parametrize('operation', ['read', 'write'])
@pytest.mark.parametrize('existing_secret', [False, True])
@pytest.mark.parametrize('error_name',
                         ['ServiceUnavailable', 'ReadTimeoutError'])
def test_profile_retries_when_bucket_policy_unavailable(
    error_name,
    policy_server,
    bucket_client,
    operation,
    existing_secret,
    legacy_policy,
    capsys,
):
    missing = ClientError({'Error': {
        'Code': 'NoSuchBucketPolicy'
    }}, 'GetBucketPolicy')
    unavailable = ClientError({'Error': {
        'Code': 'ServiceUnavailable'
    }}, 'BucketPolicy')
    if error_name == 'ReadTimeoutError':
        unavailable = ReadTimeoutError(endpoint_url='http://storage')
    stored = ({
        'Policy': json.dumps(legacy_policy)
    } if existing_secret else missing)
    bucket_client.get_bucket_policy.side_effect = [
        unavailable if operation == 'read' else stored,
        stored,
    ]
    if operation == 'write':
        bucket_client.put_bucket_policy.side_effect = [unavailable, None]
    attachments = copy.deepcopy(DATA_CORRECT_ATTACHMENTS["attachments"])
    with mock.patch.object(sync, 'iam') as iam:
        if existing_secret:
            result = post_sync(policy_server, PARENT, attachments)
            assert EXISTING_SECRET in result['attachments']
            assert any(
                item["kind"] == "ConfigMap" for item in result["attachments"])
        else:
            attachments['Secret.v1'].clear()
            with pytest.raises(requests.HTTPError, match='503') as failure:
                post_sync(policy_server, PARENT, attachments)
            assert error_name not in failure.value.response.text
        assert (f'{operation} bucket policy: {error_name}'
                in capsys.readouterr().err)
        iam.create_access_key.assert_not_called()
    bucket_client.reset_mock()
    result = synchronize_profile_with_credentials(policy_server,
                                                  existing_secret)
    bucket_client.put_bucket_policy.assert_called_once()
    assert any(resource['metadata']['name'] == 'mlpipeline-minio-artifact'
               for resource in result['attachments'])
