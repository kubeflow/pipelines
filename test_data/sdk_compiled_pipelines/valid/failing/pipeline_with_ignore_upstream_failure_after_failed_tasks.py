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
"""Tasks that use .ignore_upstream_failure() after several failed tasks.

The cleanup tasks run, and the run still fails.
"""

from kfp import compiler, dsl


@dsl.component
def fail(message: str) -> None:
    import sys

    print(message)
    sys.exit(1)


@dsl.component
def cleanup(message: str) -> None:
    print(message)


@dsl.pipeline(name='pipeline-with-ignore-upstream-failure-after-failed-tasks')
def my_pipeline() -> None:
    # Caching is off for the tasks the end-to-end test counts: tasks with the
    # same inputs would otherwise be cache hits and run no executor.
    first = fail(message='first')
    second = fail(message='second')
    cleanup(message='after both').after(
        first, second
    ).ignore_upstream_failure().set_caching_options(False)

    with dsl.ParallelFor([1, 2]) as number:
        failed = fail(message='in a loop')
        cleanup(message='first after the loop task').after(
            failed
        ).ignore_upstream_failure().set_caching_options(False)
        cleanup(message='second after the loop task').after(
            failed
        ).ignore_upstream_failure().set_caching_options(False)

    cleanup(message='after the loop').after(
        failed
    ).ignore_upstream_failure().set_caching_options(False)


if __name__ == '__main__':
    compiler.Compiler().compile(
        pipeline_func=my_pipeline, package_path=__file__.replace('.py', '.yaml')
    )
