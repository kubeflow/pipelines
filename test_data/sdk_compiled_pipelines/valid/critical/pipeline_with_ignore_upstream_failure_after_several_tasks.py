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
"""Tasks that use .ignore_upstream_failure() after several upstream tasks.

Each check fails its task if it starts before its upstream tasks have
produced their outputs. The end-to-end test requires every check to run
the expected number of times and to succeed each time.
"""

from typing import List, Optional

from kfp import compiler, dsl


@dsl.component
def produce(value: str) -> str:
    return value


@dsl.component
def double(number: int) -> int:
    return 2 * number


@dsl.component
def check_both(first: str = 'missing', second: str = 'missing') -> None:
    if (first, second) != ('first', 'second'):
        raise ValueError(
            f'Expected the outputs of both upstream tasks, got {first!r} and {second!r}.'
        )


@dsl.component
def check_collected(numbers: Optional[List[int]] = None) -> None:
    if sorted(numbers or []) != [2, 4]:
        raise ValueError(
            f'Expected the outputs of every iteration, got {numbers!r}.'
        )


@dsl.component
def check_value(value: str = 'missing', expected: str = '') -> None:
    if value != expected:
        raise ValueError(f'Expected {expected!r}, got {value!r}.')


@dsl.component
def check_positive(number: int = 0) -> None:
    if number <= 0:
        raise ValueError(
            f'Expected the output of this iteration, got {number!r}.'
        )


@dsl.pipeline(name='pipeline-with-ignore-upstream-failure-after-several-tasks')
def my_pipeline() -> None:
    # Caching is off for the tasks the end-to-end test counts: tasks with the
    # same inputs would otherwise be cache hits and run no executor.
    # Runs once, after both upstream tasks.
    first = produce(value='first')
    second = produce(value='second')
    check_both(
        first=first.output, second=second.output
    ).ignore_upstream_failure().set_caching_options(False)

    with dsl.ParallelFor([1, 2]) as number:
        doubled = double(number=number)
        # Two tasks after the same upstream task: both run, in each iteration.
        check_positive(
            number=doubled.output
        ).ignore_upstream_failure().set_caching_options(False)
        check_positive(
            number=doubled.output
        ).ignore_upstream_failure().set_caching_options(False)

    # Runs once, after the loop.
    check_collected(
        numbers=dsl.Collected(doubled.output)
    ).ignore_upstream_failure().set_caching_options(False)

    # Two tasks after the same upstream task: both run.
    shared = produce(value='shared')
    check_value(
        value=shared.output, expected='shared'
    ).ignore_upstream_failure().set_caching_options(False)
    check_value(
        value=shared.output, expected='shared'
    ).ignore_upstream_failure().set_caching_options(False)


if __name__ == '__main__':
    compiler.Compiler().compile(
        pipeline_func=my_pipeline, package_path=__file__.replace('.py', '.yaml')
    )
