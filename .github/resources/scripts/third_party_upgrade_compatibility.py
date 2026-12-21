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
"""Exercise rendered storage/profile manifests across a persistent-volume
upgrade."""

import argparse
import base64
from contextlib import contextmanager
import hashlib
import json
from pathlib import Path
import subprocess
import sys
import time
import urllib.request

from third_party_upgrade_scan import build_profile_image
from third_party_upgrade_scan import image_reference
import yaml

ROOT = Path(__file__).resolve().parents[3]
SEAWEED = ROOT / 'manifests/kustomize/third-party/seaweedfs/base'
PROFILE = (
    ROOT /
    'manifests/kustomize/base/installs/multi-user/pipelines-profile-controller')
CLUSTER = 'third-party-upgrade'
BUCKET = 'mlpipeline'
S3_LOCAL_PORT = 18333
S3_PORT = 8333
PROFILE_LOCAL_PORT = 18080
PROFILE_PORT = 8080
ROLLOUT_TIMEOUT = '360s'
PAYLOAD = b'KFP persistent upgrade compatibility\x00\xff\n' * 128


def run(*args, data=None):
    """Run a command and retain its diagnostic output on failure."""
    try:
        return subprocess.run(
            args, input=data, text=True, capture_output=True, check=True).stdout
    except subprocess.CalledProcessError as error:
        print(error.stderr or error.stdout or str(error), file=sys.stderr)
        raise


def kubectl(*args, data=None):
    return run(
        'kubectl',
        '--context',
        f'kind-{CLUSTER}',
        '-n',
        'kubeflow',
        *args,
        data=data,
    )


def rendered(path):
    return list(yaml.safe_load_all(run('kustomize', 'build', str(path))))


def apply(objects):
    kubectl('apply', '-f', '-', data=yaml.safe_dump_all(objects))


def wait_ready(name):
    kubectl(
        'rollout',
        'status',
        f'deployment/{name}',
        f'--timeout={ROLLOUT_TIMEOUT}',
    )


@contextmanager
def forward(deployment, local, remote, evidence):
    with (evidence / f'port-forward-{deployment}-{local}.log').open('a') as log:
        process = subprocess.Popen(
            [
                'kubectl',
                '--context',
                f'kind-{CLUSTER}',
                '-n',
                'kubeflow',
                'port-forward',
                f'deployment/{deployment}',
                f'{local}:{remote}',
            ],
            stdout=log,
            stderr=log,
        )
        try:
            url = f'http://127.0.0.1:{local}'
            health = '/healthz' if remote == PROFILE_PORT else '/status'
            for _ in range(60):
                if process.poll() is not None:
                    raise RuntimeError(
                        f'Port-forward for {deployment} stopped; inspect its log'
                    )
                try:
                    with urllib.request.urlopen(url + health, timeout=2):
                        break
                except OSError:
                    time.sleep(1)
            else:
                raise RuntimeError(f'{deployment} did not become reachable')
            yield url
        finally:
            process.terminate()
            process.wait(timeout=10)


def secret_credentials(secret):
    """Read Kubernetes Secret values using stringData-over-data precedence."""
    values = []
    for key in ('accesskey', 'secretkey'):
        try:
            if key in secret.get('stringData', {}):
                value = secret['stringData'][key]
            else:
                value = base64.b64decode(
                    secret['data'][key], validate=True).decode('utf-8')
            if not isinstance(value, str) or not value:
                raise ValueError('Empty or non-string credential')
        except (KeyError, TypeError, ValueError) as error:
            raise ValueError(f'Secret has invalid or missing {key}') from error
        values.append(value)
    return tuple(values)


def client(endpoint, access, secret):
    import boto3
    from botocore.config import Config

    return boto3.client(
        's3',
        endpoint_url=endpoint,
        aws_access_key_id=access,
        aws_secret_access_key=secret,
        region_name='us-east-1',
        config=Config(
            s3={'addressing_style': 'path'},
            retries={'max_attempts': 4},
            request_checksum_calculation='when_required',
            response_checksum_validation='when_required',
        ),
    )


def sync_profile(endpoint, namespace, secret=None):
    attachments = {
        kind: {} for kind in (
            'Secret.v1',
            'ConfigMap.v1',
            'Deployment.apps/v1',
            'Service.v1',
        )
    }
    if secret:
        attachments['Secret.v1'][f'{namespace}/mlpipeline-minio-artifact'] = (
            secret)
    body = {
        'object': {
            'metadata': {
                'name': namespace,
                'labels': {
                    'pipelines.kubeflow.org/enabled': 'true'
                },
            }
        },
        'attachments': attachments,
    }
    request = urllib.request.Request(
        endpoint + '/sync',
        data=json.dumps(body).encode(),
        headers={'Content-Type': 'application/json'},
    )
    with urllib.request.urlopen(request, timeout=60) as response:
        result = json.load(response)
    credentials = [
        item for item in result['attachments']
        if item.get('kind') == 'Secret' and
        item.get('metadata', {}).get('name') == 'mlpipeline-minio-artifact'
    ]
    if len(credentials) != 1:
        raise ValueError(
            'Expected one artifact credential Secret; inspect profile reconciliation output'
        )
    return credentials[0]


def verify_payload(s3, key):
    actual = s3.get_object(Bucket=BUCKET, Key=key)['Body'].read()
    if actual != PAYLOAD:
        raise AssertionError(f'Persistent object {key} changed during upgrade')


def verify_state(s3):
    verify_payload(s3, 'shared/before-upgrade')
    rules = s3.get_bucket_lifecycle_configuration(Bucket=BUCKET)['Rules']
    if (len(rules) != 1 or rules[0].get('ID') != 'private-artifacts' or
            rules[0].get('Status') != 'Enabled' or rules[0].get('Filter') != {
                'Prefix': 'private-artifacts'
            } or rules[0].get('Expiration') != {
                'Days': 30
            }):
        raise AssertionError(
            'Lifecycle configuration changed; inspect the private-artifacts rule scope and retention'
        )


def seed_old_store(storage, baseline_image, evidence):
    """Seed retained objects and lifecycle configuration on the baseline
    image."""
    credentials = [
        obj for obj in storage if obj.get('kind') == 'Secret' and
        obj.get('metadata', {}).get('name') == 'mlpipeline-minio-artifact'
    ]
    if len(credentials) != 1:
        raise ValueError(
            'Expected exactly one rendered mlpipeline-minio-artifact Secret')
    admin_credentials = secret_credentials(credentials[0])
    deployment = next(obj for obj in storage if obj['kind'] == 'Deployment')
    deployment['spec']['template']['spec']['containers'][0]['image'] = (
        baseline_image)
    apply([
        {
            'apiVersion': 'v1',
            'kind': 'Namespace',
            'metadata': {
                'name': 'kubeflow'
            },
        },
        {
            'apiVersion': 'v1',
            'kind': 'ConfigMap',
            'metadata': {
                'name': 'pipeline-install-config'
            },
            'data': {
                'appVersion': 'compatibility',
                'ARTIFACT_RETENTION_DAYS': '30',
            },
        },
    ])
    apply(storage)
    wait_ready('seaweedfs')
    (evidence / 'before-upgrade-pods.json').write_text(
        kubectl('get', 'pods', '-o', 'json'))
    pvc_uid = json.loads(kubectl('get', 'pvc', 'seaweedfs-pvc', '-o',
                                 'json'))['metadata']['uid']
    with forward('seaweedfs', S3_LOCAL_PORT, S3_PORT, evidence) as endpoint:
        s3 = client(endpoint, *admin_credentials)
        s3.put_object(Bucket=BUCKET, Key='shared/before-upgrade', Body=PAYLOAD)
        s3.put_bucket_lifecycle_configuration(
            Bucket=BUCKET,
            LifecycleConfiguration={
                'Rules': [{
                    'ID': 'private-artifacts',
                    'Status': 'Enabled',
                    'Filter': {
                        'Prefix': 'private-artifacts'
                    },
                    'Expiration': {
                        'Days': 30
                    },
                }]
            },
        )
        verify_state(s3)
    return admin_credentials, pvc_uid


def upgrade_store(target):
    """Upgrade the deployed store while retaining its PVC."""
    kubectl('set', 'image', 'deployment/seaweedfs', f'seaweedfs={target}')
    wait_ready('seaweedfs')


def verify_root_browse(user):
    for parameters in ({'Prefix': ''}, {}):
        pages = user.get_paginator('list_objects_v2').paginate(
            Bucket=BUCKET, Delimiter='/', **parameters)
        found_shared = False
        for page in pages:
            if any(prefix['Prefix'] == 'shared/'
                   for prefix in page.get('CommonPrefixes', [])):
                found_shared = True
        if not found_shared:
            raise AssertionError(
                'Retained profile could not browse shared/ after upgrade')


def exercise_profile(admin_credentials: tuple[str, str],
                     evidence: Path,
                     namespace: str = 'compat-user',
                     retained_secret: dict | None = None) -> dict:
    """Check retained data and issue reusable credentials through the
    webhook."""
    # The webhook is invoked directly; installing Metacontroller is unnecessary for this contract test.
    profile = [
        obj for obj in rendered(PROFILE) if obj['kind'] != 'DecoratorController'
    ]
    reference = image_reference(ROOT, 'profile-controller')
    sha = run('git', '-C', str(ROOT), 'rev-parse', 'HEAD').strip()
    build = build_profile_image(ROOT, reference, sha)
    if build:
        run('kind', 'load', 'docker-image', '--name', CLUSTER, build['image'])
        deployment = next(
            obj for obj in profile if obj['kind'] == 'Deployment' and
            obj['metadata']['name'] == 'kubeflow-pipelines-profile-controller')
        container = next(
            item
            for item in deployment['spec']['template']['spec']['containers']
            if item['name'] == 'profile-controller')
        container['image'] = build['image']
        container['imagePullPolicy'] = 'Never'
        image = json.loads(run('docker', 'image', 'inspect', build['image']))[0]
        build['image_id'] = image['Id']
        (evidence /
         'profile-runtime.json').write_text(json.dumps(build, indent=2) + '\n')
    apply(profile)
    wait_ready('kubeflow-pipelines-profile-controller')
    with forward('seaweedfs', S3_LOCAL_PORT, S3_PORT, evidence) as endpoint:
        s3 = client(endpoint, *admin_credentials)
        verify_state(s3)
        if retained_secret:
            # Check controller-first migration before another sync can repair it.
            verify_root_browse(
                client(endpoint, *secret_credentials(retained_secret)))
        with forward(
                'kubeflow-pipelines-profile-controller',
                PROFILE_LOCAL_PORT,
                PROFILE_PORT,
                evidence,
        ) as webhook:
            secret = sync_profile(webhook, namespace)
            # Exercise migration with an existing key on both the old and
            # upgraded stores, corresponding to the two rollout orders.
            s3.put_bucket_policy(
                Bucket=BUCKET,
                Policy=(PROFILE /
                        'testdata/4.54-bucket-policy.json').read_text())
            repeated = sync_profile(webhook, namespace, secret)
            if repeated['data'] != secret['data']:
                raise AssertionError(
                    'Profile reconciliation replaced existing credentials')
        user = client(
            endpoint,
            *secret_credentials(secret),
        )
        user.put_object(
            Bucket=BUCKET,
            Key=f'private-artifacts/{namespace}/after-upgrade',
            Body=PAYLOAD,
        )
        verify_root_browse(user)
        verify_payload(user, f'private-artifacts/{namespace}/after-upgrade')
        verify_state(s3)
    kubectl('rollout', 'restart',
            'deployment/kubeflow-pipelines-profile-controller')
    wait_ready('kubeflow-pipelines-profile-controller')
    with forward(
            'kubeflow-pipelines-profile-controller',
            PROFILE_LOCAL_PORT,
            PROFILE_PORT,
            evidence,
    ) as webhook:
        if (sync_profile(webhook, namespace, secret)['data'] != secret['data']):
            raise AssertionError(
                'Profile restart replaced existing credentials')
    return secret


def verify_after_restart(admin_credentials, secret, pvc_uid, evidence):
    """Require both credentials and data to survive a restart on the same
    PVC."""
    kubectl('rollout', 'restart', 'deployment/seaweedfs')
    wait_ready('seaweedfs')
    with forward('seaweedfs', S3_LOCAL_PORT, S3_PORT, evidence) as endpoint:
        verify_state(client(endpoint, *admin_credentials))
        user = client(
            endpoint,
            *secret_credentials(secret),
        )
        verify_root_browse(user)
        verify_payload(user, 'private-artifacts/compat-user/after-upgrade')
    final_uid = json.loads(
        kubectl('get', 'pvc', 'seaweedfs-pvc', '-o', 'json'))['metadata']['uid']
    if final_uid != pvc_uid:
        raise AssertionError('Upgrade replaced the PVC')


def write_result(evidence, baseline_image, target, pvc_uid):
    """Record the actual image pair and verified persistence boundaries."""
    (evidence / 'result.json').write_text(
        json.dumps(
            {
                'result':
                    'passed',
                'old_image':
                    baseline_image,
                'new_image':
                    target,
                'pvc_uid':
                    pvc_uid,
                'payload_sha256':
                    hashlib.sha256(PAYLOAD).hexdigest(),
                'checks': [
                    'old-image-write',
                    'upgrade-read',
                    'lifecycle-persistence',
                    'profile-health',
                    'profile-iam-credentials',
                    'profile-idempotence',
                    'profile-restart-credentials',
                    'new-image-write',
                    'restart-read',
                    'restart-credentials',
                    'same-pvc',
                ],
            },
            indent=2,
        ) + '\n')


def storage_image(storage):
    """Select exactly one SeaweedFS container from rendered manifests."""
    images = [
        container['image'] for obj in storage
        if obj.get('kind') == 'Deployment' and
        obj.get('metadata', {}).get('name') == 'seaweedfs'
        for container in obj['spec']['template']['spec']['containers']
        if container.get('name') == 'seaweedfs'
    ]
    if len(images) != 1:
        raise ValueError(
            'Expected one rendered SeaweedFS image; check the baseline manifests'
        )
    return images[0]


def exercise(evidence, baseline):
    """Validate a base-ref to candidate store upgrade and profile contract."""
    storage = rendered(SEAWEED)
    target = storage_image(storage)
    baseline_image = storage_image(
        rendered(baseline / SEAWEED.relative_to(ROOT)))
    credentials, pvc_uid = seed_old_store(storage, baseline_image, evidence)
    secret = exercise_profile(credentials, evidence)
    upgrade_store(target)
    exercise_profile(
        credentials,
        evidence,
        namespace='compat-after-upgrade',
        retained_secret=secret)
    verify_after_restart(credentials, secret, pvc_uid, evidence)
    write_result(evidence, baseline_image, target, pvc_uid)


def delete_cluster():
    """Attempt cleanup without replacing the original validation failure."""
    try:
        run('kind', 'delete', 'cluster', '--name', CLUSTER)
    except (OSError, subprocess.CalledProcessError) as error:
        print(
            f'Cluster cleanup failed; delete {CLUSTER} manually: {error}',
            file=sys.stderr,
        )


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--evidence', type=Path, required=True)
    parser.add_argument('--baseline', type=Path, required=True)
    args = parser.parse_args()
    args.evidence.mkdir(parents=True, exist_ok=True)
    try:
        run(
            'kind',
            'create',
            'cluster',
            '--name',
            CLUSTER,
            '--image',
            'kindest/node:v1.36.1',
            '--wait',
            '120s',
        )
        exercise(args.evidence, args.baseline)
    finally:
        for name, command in {
                'pods.json': ('get', 'pods', '-o', 'json'),
                'events.txt': (
                    'get',
                    'events',
                    '--sort-by=.metadata.creationTimestamp',
                ),
                'seaweedfs.log': (
                    'logs',
                    'deployment/seaweedfs',
                    '--all-containers=true',
                ),
                'profile.log': (
                    'logs',
                    'deployment/kubeflow-pipelines-profile-controller',
                ),
        }.items():
            try:
                (args.evidence / name).write_text(kubectl(*command))
            except (OSError, subprocess.CalledProcessError) as error:
                (args.evidence / name).write_text(
                    getattr(error, 'stderr', None) or str(error))
        delete_cluster()


if __name__ == '__main__':
    main()
