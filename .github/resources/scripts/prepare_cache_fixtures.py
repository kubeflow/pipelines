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
"""Prepare offline cache and MLflow test fixtures."""

import argparse
import copy
from pathlib import Path

import yaml

ROOT = Path(__file__).resolve().parents[3]
FIXTURES = {
    'hello-world-with-returning-component.yaml': {
        'exec-comp': ('python:3.12', '2.13.0')
    },
    'pvc-mount.yaml': {
        'exec-consumer': ('python:3.11', '2.14.2'),
        'exec-producer': ('python:3.11', '2.14.2'),
    },
}


MLFLOW_FIXTURES = {
    'valid/critical/add_numbers.yaml': {
        'exec-add-numbers': ('python:3.11', '2.14.6')
    },
    'valid/critical/parallel_for_after_dependency.yaml': {
        name: ('python:3.11', '2.14.3')
        for name in ('exec-print-op', 'exec-print-op-2', 'exec-print-op-3')
    },
    'valid/failing/fail_v2.yaml': {'exec-fail': ('python:3.11', '2.14.3')},
}


def installer(version):
    """Match the complete generated installer, rejecting extra dependencies."""
    return (
        '\nif ! [ -x "$(command -v pip)" ]; then\n'
        '    python3 -m ensurepip || python3 -m ensurepip --user || apt-get install python3-pip\n'
        'fi\n\nPIP_DISABLE_PIP_VERSION_CHECK=1 python3 -m pip install --quiet --no-warn-script-location '
        f"'kfp=={version}' '--no-deps' "
        '\'typing-extensions>=3.7.4,<5; python_version<"3.9"\' '
        '&& "$0" "$@"\n'
    )


def fixture_image(base, version):
    return f'kfp-cache-fixture:{version}-python{base.split(":")[1]}'


def transform(
    name: str,
    documents: list[dict],
    image: str | None = None,
    *,
    fixtures: dict[str, dict[str, tuple[str, str]]] = FIXTURES,
) -> list[dict]:
    """Change only the image and SDK installer prefix."""
    if name not in fixtures or not documents:
        raise ValueError(f'Unsupported pipeline fixture: {name}')
    result = copy.deepcopy(documents)
    executors = result[0]['deploymentSpec']['executors']
    if set(executors) != set(fixtures[name]):
        raise ValueError(f'Unexpected executors in {name}')
    for name, (base, version) in fixtures[name].items():
        container = executors[name]['container']
        command = container['command']
        if (
            container['image'] != base
            or len(command) != 7
            or command[:3] != ['sh', '-c', installer(version)]
            or command[3:5] != ['sh', '-ec']
            or '_KFP_RUNTIME=true python3 -m kfp.dsl.executor_main'
            not in command[5]
        ):
            raise ValueError(
                f'Unexpected SDK installer or executor command in {name}'
            )
        container['image'] = image or fixture_image(base, version)
        container['command'] = command[3:]
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('output', type=Path, nargs='?')
    parser.add_argument('--image-matrix', action='store_true')
    parser.add_argument('--mlflow-image')
    args = parser.parse_args()
    if args.image_matrix:
        for base, version in sorted(
            {
                pair
                for executors in FIXTURES.values()
                for pair in executors.values()
            }
        ):
            print(base, version, fixture_image(base, version))
        return
    if args.output is None:
        parser.error('output is required unless --image-matrix is used')
    fixtures = MLFLOW_FIXTURES if args.mlflow_image else FIXTURES
    directory = ROOT / (
        'test_data/sdk_compiled_pipelines'
        if args.mlflow_image
        else 'backend/test/v2/resources'
    )
    prepared = {}
    for name in fixtures:
        documents = list(yaml.safe_load_all((directory / name).read_text()))
        prepared[name] = yaml.safe_dump_all(
            transform(name, documents, args.mlflow_image, fixtures=fixtures),
            sort_keys=False,
        )
    if args.mlflow_image:
        # UBI shell components don't use the Python SDK.
        name = 'valid/critical/producer_consumer_param_pipeline.yaml'
        prepared[name] = (directory / name).read_text()
    for name, content in prepared.items():
        destination = args.output / name
        destination.parent.mkdir(parents=True, exist_ok=True)
        destination.write_text(content)


if __name__ == '__main__':
    main()
