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

from kfp import compiler
from kfp import dsl
from kfp import kubernetes


@dsl.container_component
def wait_for_termination() -> dsl.ContainerSpec:
    return dsl.ContainerSpec(
        image='alpine:3.23',
        command=['sleep', '600'],
    )


@dsl.pipeline(name='argo-compatibility-parallel-termination')
def parallel_termination() -> None:
    for branch in ('left', 'right'):
        task = wait_for_termination().set_caching_options(False)
        kubernetes.add_pod_label(task, 'kfp-termination-branch', branch)


if __name__ == '__main__':
    compiler.Compiler().compile(
        pipeline_func=parallel_termination,
        package_path=__file__.replace('.py', '.yaml'),
    )
