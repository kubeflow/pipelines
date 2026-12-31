# Copyright 2020-2021 The Kubeflow Authors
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

import base64
import copy
import hashlib
import json
import os
from fnmatch import fnmatchcase
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import TYPE_CHECKING, Any

try:
    import botocore.session
except ModuleNotFoundError as error:
    if error.name != 'botocore':
        raise
    # AWS CLI 1.46+ bundles botocore and registers its import alias on startup.
    import awscli  # noqa: F401
    import botocore.session

from botocore.config import Config

if TYPE_CHECKING:
    from botocore.client import BaseClient


class BucketPolicyUnavailable(Exception):
    """Policy setup must succeed before the controller issues new keys."""


class ProfileKeysUnavailable(Exception):
    """IAM has not yet confirmed which profile credential to keep."""


class ReservedProfileName(Exception):
    """The namespace matches the bundled storage administrator."""


BUNDLED_S3_ENDPOINT = 'http://seaweedfs.kubeflow:8333'
BUNDLED_IAM_ENDPOINT = 'http://seaweedfs.kubeflow:8111'
# SeaweedFS provisions this shared identity for the API server and controller.
BUNDLED_ADMIN_USER = 'kubeflow-admin'
S3_BUCKET_NAME = 'mlpipeline'
HEALTHZ_PATH = '/healthz'
# Argo mounts this Secret from the workflow's namespace into every agent Pod,
# so TLS installations need a copy of the kubeflow-namespace CA per profile.
DRIVER_AGENT_CA_SECRET_NAME = 'argo-workflows-agent-ca-certificates'
# Metacontroller records each returned attachment in this annotation and
# three-way merges against it on the next sync.
LAST_APPLIED_ANNOTATION = 'metacontroller.k8s.io/last-applied-configuration'
# Metadata worth echoing back for a Secret this controller does not rewrite.
# Server- and Metacontroller-owned fields such as resourceVersion, uid, and
# ownerReferences change on every write, so returning them would alter the
# last-applied annotation each cycle and reconcile InPlace Secrets forever.
PRESERVED_SECRET_METADATA = ('name', 'namespace', 'labels', 'annotations')

session = botocore.session.get_session()
# S3 client for lifecycle policy management
s3_endpoint_url = os.environ.get('S3_ENDPOINT_URL', BUNDLED_S3_ENDPOINT)
s3 = session.create_client(
    's3', region_name='foobar', endpoint_url=s3_endpoint_url
)
# Bound policy and key cleanup requests so Metacontroller can retry a failed sync.
storage_config = Config(
    connect_timeout=1, read_timeout=2, retries={'total_max_attempts': 1}
)
policy_client = session.create_client(
    's3',
    region_name='foobar',
    endpoint_url=s3_endpoint_url,
    config=storage_config,
)


def storage_error_code(error):
    response = getattr(error, 'response', None) or {}
    return response.get('Error', {}).get('Code') or type(error).__name__


BUCKET_LIST_ACTIONS = (
    's3:listbucket',
    's3:listbucketversions',
    's3:listbucketmultipartuploads',
)


def has_listing_isolation(statements, managed_rules):
    """Require the KFP deny and reject unrecognized bucket listing grants."""
    if managed_rules['DenyOtherDeepList'] not in statements:
        return False
    for rule in statements:
        if rule.get('Effect') == 'Deny' or rule in managed_rules.values():
            continue
        # A broad allow can grant flat listings even with the private-prefix deny.
        actions = rule.get('Action')
        if isinstance(actions, str):
            actions = [actions]
        if not isinstance(actions, list) or not actions:
            return False
        if any(
            not isinstance(action, str) or fnmatchcase(name, action.lower())
            for action in actions
            for name in BUCKET_LIST_ACTIONS
        ):
            return False
    return True


def reconcile_stored_policy(stored_policy, desired_policy, *, provisioning):
    """Verify new-key isolation and migrate recognized 4.54 policies."""
    if not isinstance(stored_policy, dict):
        raise BucketPolicyUnavailable('Expected a bucket policy object')
    statements = stored_policy.get('Statement', [])
    if not isinstance(statements, list) or not all(
        isinstance(rule, dict) and isinstance(rule.get('Sid', ''), str)
        for rule in statements
    ):
        raise BucketPolicyUnavailable('Invalid bucket policy statements')
    managed_rules = {rule['Sid']: rule for rule in desired_policy['Statement']}
    current_root_id = 'AllowEmptyPrefixDelimitedBrowse'
    current_root_rule = managed_rules[current_root_id]
    legacy_root_id = 'AllowTopLevelDelimitedBrowse'
    managed_rules[legacy_root_id] = {
        **current_root_rule,
        'Sid': legacy_root_id,
        'Condition': {
            'Null': {'s3:prefix': 'true'},
            'StringEquals': {'s3:delimiter': '/'},
        },
    }
    if provisioning and not has_listing_isolation(statements, managed_rules):
        raise BucketPolicyUnavailable(
            'Cannot verify listing isolation; review the mlpipeline bucket policy'
        )

    # TODO(#16581): Remove this migration once upgrades from 4.54 end.
    statement_ids = {rule.get('Sid') for rule in statements}
    if legacy_root_id not in statement_ids or current_root_id in statement_ids:
        return None
    del managed_rules[current_root_id]
    stored_rules = [
        rule for rule in statements if rule.get('Sid') in managed_rules
    ]
    if (
        stored_policy.get('Version') != desired_policy['Version']
        or len(stored_rules) != len(managed_rules)
        or not all(rule in stored_rules for rule in managed_rules.values())
    ):
        print(
            'Customized 4.54 mlpipeline bucket policy; review the root browse rule'
        )
        return None
    # Keep the absent-prefix rule for controller-first rollouts and rollbacks.
    return {**stored_policy, 'Statement': [*statements, current_root_rule]}


def preserved_secret(observed):
    """Desired state for an observed Secret that only external controllers
    populate: its data and intentional metadata, without volatile fields."""
    secret = copy.deepcopy(observed)
    metadata = secret.get('metadata', {})
    secret['metadata'] = {
        key: metadata[key]
        for key in PRESERVED_SECRET_METADATA
        if key in metadata
    }
    annotations = secret['metadata'].get('annotations')
    if annotations is not None:
        annotations.pop(LAST_APPLIED_ANNOTATION, None)
        if not annotations:
            del secret['metadata']['annotations']
    return secret


def _normalize_domain(domain):
    return domain if domain.startswith('.') else '.' + domain


def artifact_server_environment(
    namespace,
    cluster_domain,
    allowed_artifact_endpoints,
    allowed_gcs_universe_domains='googleapis.com',
    http_base_url='',
    user_id_header: str | None = None,
    allowed_artifact_redirect_origins='',
):
    return [
        {
            'name': 'MINIO_ACCESS_KEY',
            'valueFrom': {
                'secretKeyRef': {
                    'key': 'accesskey',
                    'name': 'mlpipeline-minio-artifact',
                }
            },
        },
        {
            'name': 'MINIO_SECRET_KEY',
            'valueFrom': {
                'secretKeyRef': {
                    'key': 'secretkey',
                    'name': 'mlpipeline-minio-artifact',
                }
            },
        },
        {
            'name': 'ML_PIPELINE_SERVICE_HOST',
            'value': f'ml-pipeline.kubeflow{_normalize_domain(cluster_domain)}',
        },
        {'name': 'ML_PIPELINE_SERVICE_PORT', 'value': '8888'},
        {
            'name': 'FRONTEND_SERVER_NAMESPACE',
            'value': namespace,
        },
        *(
            [
                {
                    'name': 'KUBEFLOW_USERID_HEADER',
                    'value': user_id_header,
                }
            ]
            if user_id_header is not None
            else []
        ),
        {
            'name': 'CLUSTER_DOMAIN',
            'value': cluster_domain,
        },
        {
            'name': 'HTTP_BASE_URL',
            'value': http_base_url,
        },
        {
            'name': 'ALLOWED_ARTIFACT_ENDPOINTS',
            'value': allowed_artifact_endpoints,
        },
        {
            'name': 'ALLOWED_ARTIFACT_REDIRECT_ORIGINS',
            'value': allowed_artifact_redirect_origins,
        },
        {
            'name': 'ALLOWED_GCS_UNIVERSE_DOMAINS',
            'value': allowed_gcs_universe_domains,
        },
        # The shared UI server limits each user before proxying. With auth
        # disabled here, a second limit would key every user by its address.
        {
            'name': 'ARTIFACTS_RATE_LIMIT_DISABLED',
            'value': 'true',
        },
    ]


def uses_bundled_storage(object_store_host: str) -> bool:
    # Only the bundled service dedicates an IAM user to each profile.
    return (
        object_store_host == 'seaweedfs'
        and os.environ.get('AWS_ENDPOINT_URL', '').rstrip('/')
        == BUNDLED_IAM_ENDPOINT
        and os.environ.get('S3_ENDPOINT_URL', BUNDLED_S3_ENDPOINT).rstrip('/')
        == BUNDLED_S3_ENDPOINT
    )


def create_iam_client():
    # To interact with SeaweedFS user management. Region does not matter.
    endpoint_url = os.environ.get('AWS_ENDPOINT_URL')
    if endpoint_url:
        return session.create_client(
            'iam', region_name='foobar', endpoint_url=endpoint_url
        )
    return session.create_client('iam', region_name='foobar')


iam = create_iam_client()


def retire_superseded_keys(
    client: 'BaseClient', namespace: str, secret: dict[str, Any]
) -> None:
    """Keep the active key observed in the profile's artifact Secret."""
    metadata = secret.get('metadata') or {}
    if (
        not namespace
        or namespace == BUNDLED_ADMIN_USER
        or metadata.get('namespace') != namespace
        or metadata.get('deletionTimestamp')
    ):
        return
    data = secret.get('data') or {}
    try:
        current = base64.b64decode(data['accesskey'], validate=True).decode(
            'ascii'
        )
        if not current or not base64.b64decode(
            data['secretkey'], validate=True
        ):
            raise ProfileKeysUnavailable
    except (KeyError, TypeError, ValueError):
        raise ProfileKeysUnavailable from None

    # Read all pages before deleting anything. During rotation the new key
    # may not yet be visible, or may appear after the old one.
    pages = client.get_paginator('list_access_keys').paginate(
        UserName=namespace
    )
    keys = {}
    for page in pages:
        if page.get('IsTruncated') and not page.get('Marker'):
            raise ProfileKeysUnavailable
        for key in page['AccessKeyMetadata']:
            if not all(
                key.get(field)
                for field in ('UserName', 'AccessKeyId', 'Status')
            ):
                raise ProfileKeysUnavailable
            if key['UserName'] == namespace:
                keys[key['AccessKeyId']] = key['Status']
    if keys.get(current) != 'Active':
        raise ProfileKeysUnavailable
    for key_id in keys:
        if key_id != current:
            client.delete_access_key(UserName=namespace, AccessKeyId=key_id)


def main():
    settings = get_settings_from_env()
    server = server_factory(**settings)
    server.serve_forever()


def get_settings_from_env(
    controller_port=None,
    frontend_image=None,
    frontend_tag=None,
    disable_istio_sidecar=None,
    artifacts_proxy_enabled=None,
    allowed_artifact_endpoints=None,
    allowed_gcs_universe_domains=None,
    artifact_retention_days=None,
    cluster_domain=None,
    object_store_host=None,
    http_base_url=None,
    driver_agent_ca_cert_path=None,
    user_id_header: str | None = None,
    allowed_artifact_redirect_origins=None,
):
    """Returns a dict of settings from environment variables relevant to the
    controller.

    Environment settings can be overridden by passing them here as arguments.

    Settings are pulled from the all-caps version of the setting name.  The
    following defaults are used if those environment variables are not set
    to enable backwards compatibility with previous versions of this script:
        frontend_image: ghcr.io/kubeflow/kfp-frontend
        frontend_tag: value of KFP_VERSION environment variable
        disable_istio_sidecar: Required (no default)
    """
    settings = dict()
    settings['controller_port'] = controller_port or os.environ.get(
        'CONTROLLER_PORT', '8080'
    )

    settings['frontend_image'] = frontend_image or os.environ.get(
        'FRONTEND_IMAGE', 'ghcr.io/kubeflow/kfp-frontend'
    )

    settings['artifacts_proxy_enabled'] = (
        artifacts_proxy_enabled
        or os.environ.get('ARTIFACTS_PROXY_ENABLED', 'false')
    )

    settings['http_base_url'] = (
        http_base_url
        if http_base_url is not None
        else os.environ.get('HTTP_BASE_URL', '')
    )

    settings['allowed_artifact_endpoints'] = (
        allowed_artifact_endpoints
        if allowed_artifact_endpoints is not None
        else os.environ.get('ALLOWED_ARTIFACT_ENDPOINTS', '')
    )
    settings['allowed_artifact_redirect_origins'] = (
        allowed_artifact_redirect_origins
        if allowed_artifact_redirect_origins is not None
        else os.environ.get('ALLOWED_ARTIFACT_REDIRECT_ORIGINS', '')
    )
    settings['allowed_gcs_universe_domains'] = (
        allowed_gcs_universe_domains
        if allowed_gcs_universe_domains is not None
        else os.environ.get('ALLOWED_GCS_UNIVERSE_DOMAINS', 'googleapis.com')
    )

    settings['artifact_retention_days'] = (
        artifact_retention_days or os.environ.get('ARTIFACT_RETENTION_DAYS', -1)
    )

    settings['cluster_domain'] = cluster_domain or os.environ.get(
        'CLUSTER_DOMAIN', '.svc.cluster.local'
    )

    settings['object_store_host'] = object_store_host or os.environ.get(
        'OBJECT_STORE_HOST', 'seaweedfs'
    )

    settings['driver_agent_ca_cert_path'] = (
        driver_agent_ca_cert_path
        if driver_agent_ca_cert_path is not None
        else os.environ.get('DRIVER_AGENT_CA_CERT_PATH', '')
    )

    settings['user_id_header'] = (
        user_id_header
        if user_id_header is not None
        else os.environ.get('USERID_HEADER')
    )

    # Look for specific tags for each image first, falling back to
    # previously used KFP_VERSION environment variable for backwards
    # compatibility
    settings['frontend_tag'] = (
        frontend_tag
        or os.environ.get('FRONTEND_TAG')
        or os.environ['KFP_VERSION']
    )

    settings['disable_istio_sidecar'] = (
        disable_istio_sidecar
        if disable_istio_sidecar is not None
        else os.environ.get('DISABLE_ISTIO_SIDECAR') == 'true'
    )

    return settings


def server_factory(
    frontend_image,
    frontend_tag,
    disable_istio_sidecar,
    artifacts_proxy_enabled,
    artifact_retention_days,
    allowed_artifact_endpoints='',
    cluster_domain='.svc.cluster.local',
    object_store_host='seaweedfs',
    allowed_gcs_universe_domains='googleapis.com',
    url='',
    controller_port=8080,
    http_base_url='',
    driver_agent_ca_cert_path='',
    user_id_header: str | None = None,
    allowed_artifact_redirect_origins='',
):
    """Returns a ThreadingHTTPServer populated with Handler with customized
    settings."""

    # Keep the existing provisioning client's retry policy.
    bundled_storage = uses_bundled_storage(object_store_host)
    key_client = None
    if bundled_storage:
        key_client = session.create_client(
            'iam',
            region_name='foobar',
            endpoint_url=BUNDLED_IAM_ENDPOINT,
            config=storage_config,
        )

    class Controller(BaseHTTPRequestHandler):
        def upsert_lifecycle_policy(self, bucket_name, artifact_retention_days):
            """Configures or deletes the lifecycle policy based on the
            artifact_retention_days string."""
            try:
                retention_days = int(artifact_retention_days)
            except ValueError:
                print(
                    f"ERROR: ARTIFACT_RETENTION_DAYS value '{artifact_retention_days}' is not a valid integer. Aborting policy update."
                )
                return

            # To disable lifecycle policy we need to delete it
            if retention_days <= 0:
                print(
                    f'ARTIFACT_RETENTION_DAYS is non-positive ({retention_days} days). Attempting to delete lifecycle policy.'
                )
                try:
                    response = s3.get_bucket_lifecycle_configuration(
                        Bucket=bucket_name
                    )
                    # Check if there are any enabled rules
                    has_enabled_rules = any(
                        rule.get('Status') == 'Enabled'
                        for rule in response.get('Rules', [])
                    )

                    if has_enabled_rules:
                        s3.delete_bucket_lifecycle(Bucket=bucket_name)
                        print('Successfully deleted lifecycle policy.')
                    else:
                        print('No enabled lifecycle rules found to delete.')
                except Exception:
                    print(f'Warning: No lifecycle policy exists')
                return

            # Create/update lifecycle policy
            life_cycle_policy = {
                'Rules': [
                    {
                        'Status': 'Enabled',
                        'Filter': {'Prefix': 'private-artifacts'},
                        'Expiration': {'Days': retention_days},
                        'ID': 'private-artifacts',
                    },
                ]
            }
            print('upsert_lifecycle_policy:', life_cycle_policy)

            try:
                api_response = s3.put_bucket_lifecycle_configuration(
                    Bucket=bucket_name, LifecycleConfiguration=life_cycle_policy
                )
                print('Lifecycle policy configured successfully:', api_response)
            except Exception as exception:
                if (
                    hasattr(exception, 'response')
                    and 'Error' in exception.response
                ):
                    print(
                        f'ERROR: Failed to configure lifecycle policy: {exception.response["Error"]["Code"]} - {exception}'
                    )
                else:
                    print(
                        f'ERROR: Failed to configure lifecycle policy: {exception}'
                    )

        def executor_plugin_resources(self, namespace):
            print(
                'Creating executor-plugin resources for namespace:', namespace
            )
            # Argo Workflow Executor Plugin Necessary Resources
            agent_service_account_name = (
                'ml-pipeline-driver-agent-executor-plugin'
            )
            agent_secret_name = (
                f'{agent_service_account_name}.service-account-token'
            )
            return [
                {
                    'apiVersion': 'v1',
                    'kind': 'ServiceAccount',
                    'metadata': {
                        'name': agent_service_account_name,
                        'namespace': namespace,
                        'labels': {'application-crd-id': 'kubeflow-pipelines'},
                    },
                    'secrets': [{'name': agent_secret_name}],
                },
                {
                    'apiVersion': 'rbac.authorization.k8s.io/v1',
                    'kind': 'RoleBinding',
                    'metadata': {
                        'name': 'ml-pipeline-driver-agent-executor-plugin-binding',
                        'namespace': namespace,
                    },
                    'subjects': [
                        {
                            'kind': 'ServiceAccount',
                            'name': agent_service_account_name,
                            'namespace': namespace,
                        }
                    ],
                    'roleRef': {
                        'kind': 'ClusterRole',
                        'name': 'ml-pipeline-driver-agent-executor-plugin-cluster-role',
                        'apiGroup': 'rbac.authorization.k8s.io',
                    },
                },
                {
                    'apiVersion': 'v1',
                    'kind': 'Secret',
                    'metadata': {
                        'name': agent_secret_name,
                        'namespace': namespace,
                        'annotations': {
                            'kubernetes.io/service-account.name': agent_service_account_name,
                        },
                    },
                    'type': 'kubernetes.io/service-account-token',
                },
            ]

        def driver_agent_ca_secret(self, namespace):
            """Copy of the driver-agent CA for this namespace, or None when the
            controller is not configured with one (non-TLS installations)."""
            if not driver_agent_ca_cert_path:
                return None
            # Read on every sync rather than once at startup: the file comes
            # from an optional Secret volume, so it may appear after this
            # controller starts (cert-manager issuance) and changes on rotation.
            try:
                ca_cert = Path(driver_agent_ca_cert_path).read_bytes()
            except FileNotFoundError:
                return None
            if not ca_cert:
                return None
            return {
                'apiVersion': 'v1',
                'kind': 'Secret',
                'metadata': {
                    'name': DRIVER_AGENT_CA_SECRET_NAME,
                    'namespace': namespace,
                },
                'data': {
                    'ca.crt': base64.b64encode(ca_cert).decode('utf-8'),
                },
            }

        def reconcile_bucket_list_policy(self, bucket_name, *, provisioning):
            """Bucket-wide ListBucket isolation, keyed on ${aws:username}.

            Top-level folder browsing is allowed for everyone; listing
            deeper inside another namespace's private prefix is denied.
            HeadBucket (KServe storage-initializer) is allowed. Set as a
            bucket policy because the embedded user-policy engine is
            Allow-only and cannot express Deny; SeaweedFS evaluates the
            bucket policy before it.
            """
            bucket_arn = f'arn:aws:s3:::{bucket_name}'
            policy = {
                'Version': '2012-10-17',
                'Statement': [
                    {
                        'Sid': 'AllowOwnDeepList',
                        'Effect': 'Allow',
                        'Principal': '*',
                        'Action': 's3:ListBucket',
                        'Resource': bucket_arn,
                        'Condition': {
                            'StringLike': {
                                's3:prefix': [
                                    'private-artifacts/${aws:username}/*',
                                    'private/${aws:username}/*',
                                    'artifacts/*',
                                    'shared/*',
                                ]
                            }
                        },
                    },
                    {
                        'Sid': 'AllowHeadBucket',
                        'Effect': 'Allow',
                        'Principal': '*',
                        'Action': 's3:ListBucket',
                        'Resource': bucket_arn,
                        'Condition': {
                            'StringEquals': {'s3:RequestMethod': 'HEAD'}
                        },
                    },
                    {
                        'Sid': 'AllowEmptyPrefixDelimitedBrowse',
                        'Effect': 'Allow',
                        'Principal': '*',
                        'Action': 's3:ListBucket',
                        'Resource': bucket_arn,
                        'Condition': {
                            'StringEquals': {
                                's3:prefix': '',
                                's3:delimiter': '/',
                            },
                        },
                    },
                    {
                        'Sid': 'DenyOtherDeepList',
                        'Effect': 'Deny',
                        'Principal': '*',
                        'Action': 's3:ListBucket',
                        'Resource': bucket_arn,
                        'Condition': {
                            'StringLike': {
                                's3:prefix': [
                                    'private-artifacts/*',
                                    'private/*',
                                ]
                            },
                            'StringNotLike': {
                                's3:prefix': [
                                    'private-artifacts/${aws:username}/*',
                                    'private/${aws:username}/*',
                                ]
                            },
                        },
                    },
                ],
            }
            try:
                response = policy_client.get_bucket_policy(Bucket=bucket_name)
                stored = json.loads(response['Policy'])
            except Exception as error:
                code = storage_error_code(error)
                if code != 'NoSuchBucketPolicy':
                    raise BucketPolicyUnavailable(
                        f'Failed to read bucket policy: {code}'
                    ) from error
            else:
                policy = reconcile_stored_policy(
                    stored, policy, provisioning=provisioning
                )
                if policy is None:
                    return

            try:
                policy_client.put_bucket_policy(
                    Bucket=bucket_name, Policy=json.dumps(policy)
                )
            except Exception as error:
                raise BucketPolicyUnavailable(
                    f'Failed to write bucket policy: {storage_error_code(error)}'
                ) from error

        def sync(self, parent, attachments):
            # parent is a namespace
            namespace = parent.get('metadata', {}).get('name')

            pipeline_enabled = (
                parent.get('metadata', {})
                .get('labels', {})
                .get('pipelines.kubeflow.org/enabled')
            )

            if pipeline_enabled != 'true':
                return {'status': {}, 'attachments': []}

            s3_secret = attachments['Secret.v1'].get(
                f'{namespace}/mlpipeline-minio-artifact'
            )
            if (
                bundled_storage
                and namespace == BUNDLED_ADMIN_USER
                and not s3_secret
            ):
                raise ReservedProfileName

            driver_agent_ca_secret = self.driver_agent_ca_secret(namespace)

            # Compute status based on observed state.
            desired_status = {
                'kubeflow-pipelines-ready': len(attachments['Secret.v1'])
                == (4 if driver_agent_ca_secret else 3)
                and len(attachments['ConfigMap.v1']) == 2
                and len(attachments['Deployment.apps/v1'])
                == (1 if artifacts_proxy_enabled.lower() == 'true' else 0)
                and len(attachments['Service.v1'])
                == (1 if artifacts_proxy_enabled.lower() == 'true' else 0)
                and len(attachments['ServiceAccount.v1']) == 1
                and len(attachments['Role.rbac.authorization.k8s.io/v1']) == 0
                and len(attachments['RoleBinding.rbac.authorization.k8s.io/v1'])
                == 1
                and 'True'
                or 'False'
            }

            # Generate the desired attachment object(s).
            desired_resources = [
                {
                    'apiVersion': 'v1',
                    'kind': 'ConfigMap',
                    'metadata': {
                        'name': 'kfp-launcher',
                        'namespace': namespace,
                    },
                    'data': {
                        'defaultPipelineRoot': f'minio://{S3_BUCKET_NAME}/private-artifacts/{namespace}/v2/artifacts',
                        'clusterDomain': cluster_domain,
                    },
                },
                {
                    'apiVersion': 'v1',
                    'kind': 'ConfigMap',
                    'metadata': {
                        'name': 'artifact-repositories',
                        'namespace': namespace,
                        'annotations': {
                            'workflows.argoproj.io/default-artifact-repository': 'default-namespaced'
                        },
                    },
                    'data': {
                        'default-namespaced': json.dumps(
                            {
                                'archiveLogs': True,
                                's3': {
                                    'endpoint': f'{object_store_host}.kubeflow{_normalize_domain(cluster_domain)}:9000',
                                    'bucket': S3_BUCKET_NAME,
                                    'keyFormat': f'private-artifacts/{namespace}/{{{{workflow.name}}}}/{{{{workflow.creationTimestamp.Y}}}}/{{{{workflow.creationTimestamp.m}}}}/{{{{workflow.creationTimestamp.d}}}}/{{{{pod.name}}}}',
                                    'insecure': True,
                                    'accessKeySecret': {
                                        'name': 'mlpipeline-minio-artifact',
                                        'key': 'accesskey',
                                    },
                                    'secretKeySecret': {
                                        'name': 'mlpipeline-minio-artifact',
                                        'key': 'secretkey',
                                    },
                                },
                            }
                        )
                    },
                },
            ]

            executor_plugin_resources = self.executor_plugin_resources(
                namespace
            )
            desired_resources.extend(executor_plugin_resources)
            if driver_agent_ca_secret:
                desired_resources.append(driver_agent_ca_secret)

            if artifacts_proxy_enabled.lower() == 'true':
                desired_resources.extend(
                    [
                        {
                            'apiVersion': 'apps/v1',
                            'kind': 'Deployment',
                            'metadata': {
                                'labels': {'app': 'ml-pipeline-ui-artifact'},
                                'name': 'ml-pipeline-ui-artifact',
                                'namespace': namespace,
                            },
                            'spec': {
                                'selector': {
                                    'matchLabels': {
                                        'app': 'ml-pipeline-ui-artifact'
                                    }
                                },
                                'template': {
                                    'metadata': {
                                        'labels': {
                                            'app': 'ml-pipeline-ui-artifact'
                                        },
                                        'annotations': {
                                            **(
                                                {
                                                    'sidecar.istio.io/inject': 'false'
                                                }
                                                if disable_istio_sidecar
                                                else {}
                                            ),
                                            'kubeflow-pipelines/image-spec-hash': hashlib.sha256(
                                                f'{frontend_image}:{frontend_tag}'.encode()
                                            ).hexdigest()[:16],
                                        },
                                    },
                                    'spec': {
                                        'containers': [
                                            {
                                                'name': 'ml-pipeline-ui-artifact',
                                                'image': f'{frontend_image}:{frontend_tag}',
                                                'imagePullPolicy': 'IfNotPresent',
                                                'ports': [
                                                    {'containerPort': 3000}
                                                ],
                                                'env': artifact_server_environment(
                                                    namespace,
                                                    cluster_domain,
                                                    allowed_artifact_endpoints,
                                                    allowed_gcs_universe_domains,
                                                    http_base_url,
                                                    user_id_header,
                                                    allowed_artifact_redirect_origins,
                                                ),
                                                'resources': {
                                                    'requests': {
                                                        'cpu': '10m',
                                                        'memory': '70Mi',
                                                    },
                                                    'limits': {
                                                        'cpu': '100m',
                                                        'memory': '500Mi',
                                                    },
                                                },
                                            }
                                        ],
                                        'serviceAccountName': 'default-editor',
                                    },
                                },
                            },
                        },
                        {
                            'apiVersion': 'v1',
                            'kind': 'Service',
                            'metadata': {
                                'name': 'ml-pipeline-ui-artifact',
                                'namespace': namespace,
                                'labels': {'app': 'ml-pipeline-ui-artifact'},
                            },
                            'spec': {
                                'ports': [
                                    {
                                        'name': 'http',  # name is required to let istio understand request protocol
                                        'port': 80,
                                        'protocol': 'TCP',
                                        'targetPort': 3000,
                                    }
                                ],
                                'selector': {'app': 'ml-pipeline-ui-artifact'},
                            },
                        },
                    ]
                )
            desired_resources.extend(
                [
                    {
                        'apiVersion': 'v1',
                        'kind': 'Secret',
                        'metadata': {
                            'name': 'default-editor.service-account-token',
                            'namespace': namespace,
                            'annotations': {
                                'kubernetes.io/service-account.name': 'default-editor'
                            },
                        },
                        'type': 'kubernetes.io/service-account-token',
                    },
                ]
            )

            print('Received request:\n', json.dumps(parent, sort_keys=True))
            print(
                'Desired resources except secrets:\n',
                json.dumps(desired_resources, sort_keys=True),
            )

            # Once all supported upgrades start on SeaweedFS 4.55+, remove
            # the migration in reconcile_stored_policy and move setup into
            # the new-credentials branch before issuing the access key.
            try:
                self.reconcile_bucket_list_policy(
                    S3_BUCKET_NAME, provisioning=not s3_secret
                )
            except BucketPolicyUnavailable as error:
                self.log_error('%s', error)
                # Existing profiles can retry migration on their next sync.
                if not s3_secret:
                    raise

            if s3_secret:
                desired_resources.append(s3_secret)
                print('Using existing secret')
            else:
                print('Creating new access key.')
                s3_access_key = iam.create_access_key(UserName=namespace)

                # Per-user policy grants object access only. ListBucket scoping is
                # handled by the bucket policy because embedded user policies
                # cannot express a Deny.
                iam.put_user_policy(
                    UserName=namespace,
                    PolicyName=f'KubeflowProject{namespace}',
                    PolicyDocument=json.dumps(
                        {
                            'Version': '2012-10-17',
                            'Statement': [
                                {
                                    'Effect': 'Allow',
                                    'Action': [
                                        's3:Put*',
                                        's3:Get*',
                                        's3:List*',
                                        's3:DeleteObject',
                                    ],
                                    'Resource': [
                                        f'arn:aws:s3:::{S3_BUCKET_NAME}/artifacts/*',
                                        f'arn:aws:s3:::{S3_BUCKET_NAME}/private-artifacts/{namespace}/*',
                                        f'arn:aws:s3:::{S3_BUCKET_NAME}/private/{namespace}/*',
                                        f'arn:aws:s3:::{S3_BUCKET_NAME}/shared/*',
                                    ],
                                }
                            ],
                        }
                    ),
                )

                self.upsert_lifecycle_policy(
                    S3_BUCKET_NAME, artifact_retention_days
                )

                desired_resources.insert(
                    0,
                    {
                        'apiVersion': 'v1',
                        'kind': 'Secret',
                        'metadata': {
                            'name': 'mlpipeline-minio-artifact',
                            'namespace': namespace,
                        },
                        'data': {
                            'accesskey': base64.b64encode(
                                s3_access_key['AccessKey'][
                                    'AccessKeyId'
                                ].encode('utf-8')
                            ).decode('utf-8'),
                            'secretkey': base64.b64encode(
                                s3_access_key['AccessKey'][
                                    'SecretAccessKey'
                                ].encode('utf-8')
                            ).decode('utf-8'),
                        },
                    },
                )

            # Only the CA rotates in place; retain observed credentials and
            # service-account tokens, including controller-populated fields,
            # but not the volatile metadata that would never converge.
            for index, resource in enumerate(desired_resources):
                name = resource['metadata']['name']
                if (
                    resource['kind'] == 'Secret'
                    and name != DRIVER_AGENT_CA_SECRET_NAME
                ):
                    existing = attachments['Secret.v1'].get(
                        f'{namespace}/{name}'
                    )
                    if existing:
                        desired_resources[index] = preserved_secret(existing)

            result = {
                'status': desired_status,
                'attachments': desired_resources,
            }
            if key_client is None or parent['metadata'].get(
                'deletionTimestamp'
            ):
                return result
            # Wait for the next Secret observation. Do not request a follow-up:
            # a Secret owned by something else is never observed, so each sync
            # would issue another key.
            if not s3_secret:
                return result
            try:
                retire_superseded_keys(key_client, namespace, s3_secret)
            except Exception as error:
                self.log_error(
                    'Profile key cleanup failed (%s). Retrying in 60 seconds.',
                    storage_error_code(error),
                )
                result['resyncAfterSeconds'] = 60
            return result

        def do_GET(self):
            # Liveness/readiness endpoint; must not call external services.
            if self.path.split('?', 1)[0] == HEALTHZ_PATH:
                self.send_response(200)
                self.send_header('Content-type', 'text/plain')
                self.end_headers()
                self.wfile.write(b'ok')
            else:
                self.send_error(404)

        def log_request(self, code='-', size='-'):
            # Skip probe requests so they don't flood the controller logs.
            # Malformed requests are logged before `command`/`path` are set.
            is_probe = (
                getattr(self, 'command', None) == 'GET'
                and getattr(self, 'path', '').split('?', 1)[0] == HEALTHZ_PATH
            )
            if not is_probe:
                super().log_request(code, size)

        def do_POST(self):
            # Serve the sync() function as a JSON webhook.
            observed = json.loads(
                self.rfile.read(int(self.headers.get('content-length')))
            )
            try:
                desired = self.sync(observed['object'], observed['attachments'])
            except ReservedProfileName:
                self.send_error(
                    400,
                    f'{BUNDLED_ADMIN_USER} is reserved for bundled storage. '
                    'Use a different profile name.',
                )
                return
            except BucketPolicyUnavailable:
                self.send_error(
                    503, 'Bucket policy unavailable; retry profile provisioning'
                )
                return

            self.send_response(200)
            self.send_header('Content-type', 'application/json')
            self.end_headers()
            self.wfile.write(bytes(json.dumps(desired), 'utf-8'))

    return ThreadingHTTPServer((url, int(controller_port)), Controller)


if __name__ == '__main__':
    main()
