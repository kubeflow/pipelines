# Copyright 2026 The Kubeflow Authors
# SPDX-License-Identifier: Apache-2.0
"""Select the target API and its DNS configuration for the upgrade fixture."""

import argparse
import sys
from collections.abc import Iterable
from typing import Any

import yaml

RUNTIME_DEPLOYMENTS = (
    'workflow-controller',
    'ml-pipeline-persistenceagent',
    'ml-pipeline-scheduledworkflow',
)
RUNTIME_RESOURCES = {
    'ServiceAccount': (
        'argo',
        'pipeline-runner',
        'ml-pipeline-driver-agent-executor-plugin',
        'ml-pipeline-persistenceagent',
        'ml-pipeline-scheduledworkflow',
    ),
    'Role': (
        'argo-role',
        'pipeline-runner',
        'ml-pipeline-executor-plugin-role',
        'ml-pipeline-persistenceagent-role',
        'ml-pipeline-persistenceagent-image-pull-failure-role',
        'ml-pipeline-scheduledworkflow-role',
    ),
    'RoleBinding': (
        'argo-binding',
        'pipeline-runner-binding',
        'ml-pipeline-driver-agent-executor-plugin-binding',
        'ml-pipeline-persistenceagent-binding',
        'ml-pipeline-persistenceagent-image-pull-failure-binding',
        'ml-pipeline-scheduledworkflow-binding',
    ),
    'ClusterRole': ('argo-workflowtaskset-status',),
    'ClusterRoleBinding': ('argo-workflowtaskset-status-binding',),
    'Secret': (
        'ml-pipeline-driver-agent-executor-plugin.service-account-token',
        'pipeline-runner.service-account-token',
    ),
    'ConfigMap': ('workflow-controller-configmap', 'ml-pipeline-driver-agent'),
    'Deployment': RUNTIME_DEPLOYMENTS,
}


Resource = dict[str, Any]


def require(
    resources: Iterable[Resource],
    kind: str,
    name: str,
    namespace: str | None = 'kubeflow',
) -> Resource:
    matches = [
        resource
        for resource in resources
        if resource['kind'] == kind
        and resource['metadata']['name'] == name
        and resource['metadata'].get('namespace') == namespace
    ]
    if len(matches) != 1:
        raise ValueError(
            f'expected one {namespace or "cluster-scoped"} {kind} named {name}'
        )
    return matches[0]


def select_runtime_resources(rendered):
    resources = [resource for resource in rendered if resource]
    runtime = [
        require(
            resources,
            kind,
            name,
            None if kind.startswith('Cluster') else 'kubeflow',
        )
        for kind, names in RUNTIME_RESOURCES.items()
        for name in names
    ]
    for resource in runtime:
        if resource['kind'] == 'Deployment':
            # Applying a manifest without replicas preserves the scale-down to zero.
            resource['spec']['replicas'] = 1
    return runtime


def select_resources(
    rendered: Iterable[Resource | None], image: str, mode: str
) -> tuple[Resource, Resource]:
    resources = [resource for resource in rendered if resource]
    dns = require(resources, 'ConfigMap', 'dns-config')
    if not dns.get('data', {}).get('dbHost'):
        raise ValueError('kubeflow/dns-config needs a nonempty dbHost')
    deployment = require(resources, 'Deployment', 'ml-pipeline')
    deployment['spec']['replicas'] = 0
    pod = deployment['spec']['template']['spec']
    for container in pod.get('initContainers', []) + pod['containers']:
        for entry in container.get('env', []):
            ref = entry.get('valueFrom', {}).get('configMapKeyRef', {})
            if ref.get('name') == 'dns-config' and not ref.get('optional'):
                if ref['key'] not in dns['data']:
                    raise ValueError(
                        f'kubeflow/dns-config needs {ref["key"]} for {entry["name"]}'
                    )
    api = next(
        container
        for container in pod['containers']
        if container['name'] == 'ml-pipeline-api-server'
    )
    api['image'] = image
    if mode == 'startup-only':
        api['env'].extend(
            {'name': key, 'value': value}
            for key, value in {
                'METADATA_GRPC_SERVICE_HOST': 'metadata-grpc-service',
                'METADATA_GRPC_SERVICE_PORT': '8080',
                'MLMD_MIGRATION_AVAILABLE_DISK_BYTES': '1073741824',
                'MLMD_MIGRATION_DATABASE_BYTES': '1048576',
            }.items()
        )
    return dns, deployment


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('image')
    parser.add_argument('mode', choices=('cli-first', 'startup-only'))
    parser.add_argument('--runtime', action='store_true')
    args = parser.parse_args()
    try:
        rendered = yaml.safe_load_all(sys.stdin)
        if args.runtime:
            resources = select_runtime_resources(rendered)
        else:
            resources = select_resources(rendered, args.image, args.mode)
    except ValueError as error:
        parser.exit(1, f'{error}\n')
    yaml.safe_dump_all(resources, sys.stdout)


if __name__ == '__main__':
    main()
