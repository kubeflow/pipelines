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
"""Two tasks ignoring the failure of the same upstream task.

Each cleanup task must run exactly once. Caching is disabled on both so
that every execution schedules a pod that the end-to-end test can count.
"""

from kfp import compiler, dsl


@dsl.component
def succeed(message: str) -> str:
    """Succeeds."""
    print(message)
    return message


@dsl.component
def cleanup(marker: str):
    """Prints a marker so the cleanup execution is visible in its logs."""
    print(marker)


@dsl.pipeline(name='exit-tasks-sharing-producer')
def my_pipeline():
    shared = succeed(message='shared producer')
    cleanup(marker='first cleanup ran').after(
        shared
    ).ignore_upstream_failure().set_caching_options(False)
    cleanup(marker='second cleanup ran').after(
        shared
    ).ignore_upstream_failure().set_caching_options(False)


if __name__ == '__main__':
    compiler.Compiler().compile(
        pipeline_func=my_pipeline, package_path=__file__.replace('.py', '.yaml')
    )
