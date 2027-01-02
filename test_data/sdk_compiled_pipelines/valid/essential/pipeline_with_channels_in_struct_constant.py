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
"""Pipeline channels inside dict and list constants.

The SDK compiles a dict or list argument that contains pipeline channels
to a constant whose strings hold the channels' placeholders. Each check
fails its task, and so the run, unless every placeholder was replaced by
the channel's value, with the channel's type when the whole string is
the channel, and null when that channel has no value.
"""

from typing import Dict, List, Optional

from kfp import compiler, dsl

EXPECTED_CONFIG = {
    'n_workers': 3,
    'pvc_name': 'my-pvc',
    'paths': {'data': '/mnt/my-pvc/data'},
    'tags': ['my-pvc', 'fixed'],
    'note': None,
}
EXPECTED_ITEMS = [{'pvc': 'my-pvc', 'n_workers': 3}]

# Reads the dict from its own argument, as a container that references the
# parameter by name, {{$.inputs.parameters['config']}}, does.
CHECK_ARG = f"""
import json, sys
config = json.loads(sys.argv[1])
expected = {EXPECTED_CONFIG!r}
if config != expected:
    sys.exit(f'Expected {{expected!r}}, got {{config!r}}.')
"""


@dsl.container_component
def check_config_arg(config: Dict):
    return dsl.ContainerSpec(
        image='python:3.11', command=['python3', '-c', CHECK_ARG], args=[config]
    )


@dsl.component
def check_config(config: Dict) -> None:
    expected = {
        'n_workers': 3,
        'pvc_name': 'my-pvc',
        'paths': {'data': '/mnt/my-pvc/data'},
        'tags': ['my-pvc', 'fixed'],
        'note': None,
    }
    if config != expected:
        raise ValueError(f'Expected {expected!r}, got {config!r}.')


@dsl.component
def check_items(items: List) -> None:
    expected = [{'pvc': 'my-pvc', 'n_workers': 3}]
    if items != expected:
        raise ValueError(f'Expected {expected!r}, got {items!r}.')


@dsl.pipeline(name='pipeline-with-channels-in-struct-constant')
def my_pipeline(
    volume_name: str = 'my-pvc',
    workers: int = 3,
    note: Optional[str] = None,
) -> None:
    config = {
        'n_workers': workers,
        'pvc_name': volume_name,
        'paths': {'data': f'/mnt/{volume_name}/data'},
        'tags': [volume_name, 'fixed'],
        'note': note,
    }
    check_config_arg(config=config)
    check_config(config=config)
    check_items(items=[{'pvc': volume_name, 'n_workers': workers}])


if __name__ == '__main__':
    compiler.Compiler().compile(
        pipeline_func=my_pipeline,
        package_path=__file__.replace('.py', '.yaml'),
    )
