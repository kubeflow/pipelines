# Copyright 2024 The Kubeflow Authors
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
"""Tests for pipeline_orchestrator.py."""

import io as stdlib_io
import os
import unittest
from typing import List, NamedTuple, Optional
from unittest import mock

from google.protobuf import json_format

from kfp import dsl, local
from kfp.dsl import Dataset, Input, Model, Output, pipeline_task
from kfp.local import testing_utilities

ROOT_FOR_TESTING = './testing_root'

_KFP_PACKAGE_PATH = os.getenv('KFP_PACKAGE_PATH')


class TestRunLocalPipeline(testing_utilities.LocalRunnerEnvironmentTestCase):
    def assert_output_dir_contents(
        self,
        expected_dirs_in_pipeline_root: int,
        expected_files_in_pipeline_dir: int,
    ) -> None:
        # check that output files are correctly nested
        # and only one directory for the outer pipeline in pipeline root
        actual_dirs_in_pipeline_root = os.listdir(ROOT_FOR_TESTING)
        self.assertLen(
            actual_dirs_in_pipeline_root,
            expected_dirs_in_pipeline_root,
        )

        # and check that each task has a directory
        actual_contents_of_pipeline_dir = os.listdir(
            os.path.join(
                ROOT_FOR_TESTING,
                actual_dirs_in_pipeline_root[0],
            )
        )
        self.assertLen(
            actual_contents_of_pipeline_dir,
            expected_files_in_pipeline_dir,
        )

    def test_must_initialize(self):

        @dsl.component
        def identity(string: str) -> str:
            return string

        @dsl.pipeline
        def my_pipeline():
            identity(string='foo')

        with self.assertRaisesRegex(
            RuntimeError,
            r"Local environment not initialized\. Please run 'kfp\.local\.init\(\)' before executing tasks locally\.",
        ):
            my_pipeline()

    def test_no_io(self):
        local.init(
            local.SubprocessRunner(use_venv=False),
            pipeline_root=ROOT_FOR_TESTING,
        )

        @dsl.component()
        def pass_op():
            pass

        @dsl.pipeline
        def my_pipeline():
            pass_op()
            pass_op()

        result = my_pipeline()
        self.assertIsInstance(result, pipeline_task.PipelineTask)
        self.assertEqual(result.outputs, {})
        self.assert_output_dir_contents(1, 2)

    def test_missing_args(self):
        local.init(local.SubprocessRunner())

        @dsl.component
        def identity(string: str) -> str:
            return string

        @dsl.pipeline
        def my_pipeline(string: str) -> str:
            t1 = identity(string=string)
            t2 = identity(string=t1.output)
            return t2.output

        with self.assertRaisesRegex(
            TypeError, r'my-pipeline\(\) missing 1 required argument: string\.'
        ):
            my_pipeline()

    def test_single_return(self):
        local.init(local.SubprocessRunner(), pipeline_root=ROOT_FOR_TESTING)

        @dsl.component
        def identity(string: str) -> str:
            return string

        @dsl.pipeline
        def my_pipeline(string: str = 'text') -> str:
            t1 = identity(string=string)
            t2 = identity(string=t1.output)
            return t2.output

        task = my_pipeline()
        self.assertEqual(task.output, 'text')
        self.assert_output_dir_contents(1, 2)

    def test_static_artifact_list(self):
        local.init(local.SubprocessRunner(), pipeline_root=ROOT_FOR_TESTING)

        @dsl.component
        def make_model(name: str, model: Output[Model]):
            model.metadata['name'] = name

        @dsl.component
        def model_names(models: Input[List[Model]]) -> List[str]:
            return [model.metadata['name'] for model in models]

        @dsl.pipeline
        def my_pipeline() -> List[str]:
            models = [
                make_model(name=name).output for name in ['svc', 'xgb', 'lr']
            ]
            return model_names(models=models).output

        task = my_pipeline()

        self.assertEqual(task.output, ['svc', 'xgb', 'lr'])
        self.assert_output_dir_contents(1, 4)

    def test_static_artifact_list_into_nested_pipeline(self):
        local.init(local.SubprocessRunner(), pipeline_root=ROOT_FOR_TESTING)

        @dsl.component
        def make_model(name: str, model: Output[Model]):
            model.metadata['name'] = name

        @dsl.component
        def model_names(models: Input[List[Model]]) -> List[str]:
            return [model.metadata['name'] for model in models]

        @dsl.pipeline
        def nested(models: Input[List[Model]]) -> List[str]:
            return model_names(models=models).output

        @dsl.pipeline
        def my_pipeline() -> List[str]:
            a = make_model(name='a')
            b = make_model(name='b')
            return nested(models=[b.output, a.output, b.output]).output

        task = my_pipeline()

        self.assertEqual(task.output, ['b', 'a', 'b'])

    def test_parallel_for_keeps_outer_task_outputs(self):
        local.init(local.SubprocessRunner(), pipeline_root=ROOT_FOR_TESTING)

        @dsl.component
        def produce() -> str:
            return 'base'

        @dsl.component
        def join(values: List[str], extra: str) -> str:
            return ','.join(values + [extra])

        @dsl.pipeline
        def my_pipeline() -> List[str]:
            base = produce()
            with dsl.ParallelFor(['x', 'y']) as item:
                joined = join(values=[item, base.output], extra=base.output)
            return dsl.Collected(joined.output)

        task = my_pipeline()

        self.assertEqual(task.output, ['x,base,base', 'y,base,base'])

    def test_parallel_for_over_nested_artifact_list_input(self):
        local.init(local.SubprocessRunner(), pipeline_root=ROOT_FOR_TESTING)

        @dsl.component
        def make_model(name: str, model: Output[Model]):
            model.metadata['name'] = name

        @dsl.component
        def model_name(model: Input[Model]) -> str:
            return model.metadata['name']

        @dsl.pipeline
        def nested(models: Input[List[Model]]) -> List[str]:
            with dsl.ParallelFor(models) as model:
                name = model_name(model=model)
            return dsl.Collected(name.output)

        @dsl.pipeline
        def my_pipeline() -> List[str]:
            a = make_model(name='a')
            b = make_model(name='b')
            return nested(models=[b.output, a.output]).output

        task = my_pipeline()

        self.assertEqual(task.output, ['b', 'a'])

    def test_nested_parallel_for_keeps_outer_item(self):
        local.init(local.SubprocessRunner(), pipeline_root=ROOT_FOR_TESTING)

        @dsl.component
        def join(values: List[str]) -> str:
            return ','.join(values)

        @dsl.pipeline
        def my_pipeline(xs: List[str]) -> List[List[str]]:
            with dsl.ParallelFor(xs) as outer:
                with dsl.ParallelFor(['i1', 'i2']) as inner:
                    joined = join(values=[outer, inner])
            return dsl.Collected(joined.output)

        task = my_pipeline(xs=['s1', 's2'])

        self.assertEqual(task.output, [['s1,i1', 's1,i2'], ['s2,i1', 's2,i2']])

    def test_parallel_for_resolves_items_through_bindings(self):
        local.init(local.SubprocessRunner(), pipeline_root=ROOT_FOR_TESTING)

        @dsl.component
        def produce() -> NamedTuple('Outputs', [('groups', List[List[str]])]):
            import collections

            outputs = collections.namedtuple('Outputs', ['groups'])
            return outputs([['a', 'b'], ['c']])

        @dsl.component
        def echo(value: str) -> str:
            return value

        @dsl.pipeline
        def my_pipeline() -> List[List[str]]:
            produced = produce()
            with dsl.ParallelFor(produced.outputs['groups']) as group:
                with dsl.ParallelFor(group) as member:
                    echoed = echo(value=member)
            return dsl.Collected(echoed.output)

        task = my_pipeline()

        self.assertEqual(task.output, [['a', 'b'], ['c']])

    def test_nested_artifact_parallel_for_keeps_outer_item(self):
        local.init(local.SubprocessRunner(), pipeline_root=ROOT_FOR_TESTING)

        @dsl.component
        def make_model(name: str, model: Output[Model]):
            model.metadata['name'] = name

        @dsl.component
        def pair(x: Input[Model], y: Input[Model]) -> str:
            return f'{x.metadata["name"]},{y.metadata["name"]}'

        @dsl.pipeline
        def nested(
            xs: Input[List[Model]], ys: Input[List[Model]]
        ) -> List[List[str]]:
            with dsl.ParallelFor(xs) as x:
                with dsl.ParallelFor(ys) as y:
                    paired = pair(x=x, y=y)
            return dsl.Collected(paired.output)

        @dsl.pipeline
        def my_pipeline() -> List[List[str]]:
            a = make_model(name='a')
            b = make_model(name='b')
            c = make_model(name='c')
            d = make_model(name='d')
            return nested(
                xs=[a.output, b.output], ys=[c.output, d.output]
            ).output

        task = my_pipeline()

        self.assertEqual(task.output, [['a,c', 'a,d'], ['b,c', 'b,d']])

    def test_static_parameter_list(self):
        local.init(local.SubprocessRunner(), pipeline_root=ROOT_FOR_TESTING)

        @dsl.component
        def produce(value: str) -> str:
            return value

        @dsl.component
        def join(values: List[str]) -> str:
            return ','.join(values)

        @dsl.pipeline
        def my_pipeline() -> str:
            values = [
                produce(value=value).output for value in ['first', 'second']
            ]
            return join(values=values + ['third']).output

        task = my_pipeline()

        self.assertEqual(task.output, 'first,second,third')
        self.assert_output_dir_contents(1, 3)

    def test_static_parameter_list_preserves_item_types(self):
        local.init(local.SubprocessRunner(), pipeline_root=ROOT_FOR_TESTING)

        @dsl.component
        def produce(value: int) -> int:
            return value

        @dsl.component
        def total(values: List[int]) -> int:
            return sum(values)

        @dsl.pipeline
        def my_pipeline() -> int:
            return total(values=[produce(value=1).output, 2]).output

        task = my_pipeline()

        self.assertEqual(task.output, 3)

    def test_cleanup_reads_final_status_of_failed_and_skipped_loops(self):
        local.init(
            local.SubprocessRunner(use_venv=False),
            pipeline_root=ROOT_FOR_TESTING,
            raise_on_error=False,
        )
        markers = os.path.abspath('markers')
        os.makedirs(markers)

        @dsl.component
        def check(value: str):
            if value == 'bad':
                raise ValueError('bad value')

        @dsl.component
        def report(path: str, status: dsl.PipelineTaskFinalStatus):
            with open(path, 'w') as f:
                f.write(f'{status.state}:{status.error_code}')

        @dsl.pipeline
        def my_pipeline(values: List[str], path: str):
            with dsl.ParallelFor(values) as value:
                checked = check(value=value)
            report(path=path).after(checked).ignore_upstream_failure()

        for values, expected in [
            (['ok', 'bad'], 'FAILED:2'),
            ([], 'SKIPPED:None'),
        ]:
            with self.subTest(values=values):
                path = os.path.join(markers, str(len(values)))
                my_pipeline(values=values, path=path)
                with open(path) as f:
                    self.assertEqual(f.read(), expected)

    def test_cleanup_reads_final_status_of_loop_with_missing_items_field(self):
        local.init(
            local.SubprocessRunner(use_venv=False),
            pipeline_root=ROOT_FOR_TESTING,
            raise_on_error=False,
        )
        markers = os.path.abspath('markers')
        os.makedirs(markers)

        @dsl.component
        def echo(value: str) -> str:
            return value

        @dsl.component
        def report(
            markers: str, name: str, status: dsl.PipelineTaskFinalStatus
        ):
            import os

            with open(os.path.join(markers, name), 'w') as f:
                f.write(f'{status.state}:{status.error_code}')

        @dsl.pipeline
        def my_pipeline(groups: List[dict], markers: str):
            with dsl.ParallelFor(groups) as group:
                with dsl.ParallelFor(group.children) as child:
                    echoed = echo(value=child)
                report(markers=markers, name=group.label).after(
                    echoed
                ).ignore_upstream_failure()

        my_pipeline(
            groups=[{'label': 'g1', 'children': ['a']}, {'label': 'g2'}],
            markers=markers,
        )

        for name, expected in [('g1', 'SUCCEEDED:None'), ('g2', 'FAILED:2')]:
            with open(os.path.join(markers, name)) as f:
                self.assertEqual(f.read(), expected)

    def test_zero_iteration_loop_collects_empty_lists(self):
        local.init(
            local.SubprocessRunner(use_venv=False),
            pipeline_root=ROOT_FOR_TESTING,
        )

        @dsl.component
        def echo(value: str) -> str:
            return value

        @dsl.component
        def count(values: List[str]) -> int:
            return len(values)

        @dsl.pipeline
        def my_pipeline(values: List[str]) -> int:
            with dsl.ParallelFor(values) as value:
                echoed = echo(value=value)
            return count(values=dsl.Collected(echoed.output)).output

        self.assertEqual(my_pipeline(values=[]).output, 0)

    def test_condition_compares_backend_float64_values(self):
        local.init(
            local.SubprocessRunner(use_venv=False),
            pipeline_root=ROOT_FOR_TESTING,
        )
        markers = os.path.abspath('markers')
        os.makedirs(markers)

        @dsl.component
        def echo(value: str) -> str:
            return value

        @dsl.component
        def write(path: str, value: str):
            with open(path, 'w') as f:
                f.write(value)

        @dsl.pipeline
        def exact_integer(x: int) -> str:
            with dsl.If(x == 9007199254740993):
                exact = echo(value='exact')
            with dsl.Else():
                rounded = echo(value='rounded')
            return dsl.OneOf(exact.output, rounded.output)

        @dsl.pipeline
        def selected_number(path: str):
            with dsl.ParallelFor(['{"id": 9007199254740993}']) as item:
                with dsl.If(item.id == '9007199254740992'):
                    write(path=path, value=item.id)

        # The backend holds numbers as float64, which rounds 2**53 + 1 down.
        self.assertEqual(exact_integer(x=9007199254740993).output, 'rounded')
        path = os.path.join(markers, 'selected')
        selected_number(path=path)
        with open(path) as f:
            self.assertEqual(f.read(), '9007199254740992')

    def test_selected_unpaired_surrogate_reaches_component_as_replacement(
        self,
    ):
        local.init(
            local.SubprocessRunner(use_venv=False),
            pipeline_root=ROOT_FOR_TESTING,
        )

        @dsl.component
        def echo(value: str) -> str:
            return value

        @dsl.pipeline
        def my_pipeline() -> List[str]:
            with dsl.ParallelFor(['{"s": "\\ud800x"}']) as item:
                echoed = echo(value=item.s)
            return dsl.Collected(echoed.output)

        [echo_task] = [
            component.dag.tasks['echo']
            for component in my_pipeline.pipeline_spec.components.values()
            if 'echo' in component.dag.tasks
        ]
        self.assertEqual(
            echo_task.inputs.parameters['value'].parameter_expression_selector,
            'parseJson(string_value)["s"]',
        )
        self.assertEqual(my_pipeline().output, ['\ufffdx'])

    def test_selected_values_reach_string_inputs_as_text(self):
        local.init(
            local.SubprocessRunner(use_venv=False),
            pipeline_root=ROOT_FOR_TESTING,
        )

        @dsl.component
        def produce() -> List[dict]:
            return [{'a': 5}, {'a': 2.5}, {'a': True}, {'a': [1, 'x']}]

        @dsl.component
        def echo(value: str) -> str:
            return str(value)

        @dsl.pipeline
        def my_pipeline() -> List[str]:
            with dsl.ParallelFor(produce().output) as item:
                echoed = echo(value=item.a)
            return dsl.Collected(echoed.output)

        self.assertEqual(my_pipeline().output, ['5', '2.5', 'true', '[1,"x"]'])

    def test_missing_selected_field_fails_the_task(self):
        local.init(
            local.SubprocessRunner(use_venv=False),
            pipeline_root=ROOT_FOR_TESTING,
            raise_on_error=True,
        )

        @dsl.component
        def produce() -> List[dict]:
            return [{'a': 'x'}, {'b': 'y'}]

        @dsl.component
        def echo(value: str) -> str:
            return str(value)

        @dsl.pipeline
        def my_pipeline() -> List[str]:
            with dsl.ParallelFor(produce().output) as item:
                echoed = echo(value=item.a)
            return dsl.Collected(echoed.output)

        with self.assertRaisesRegex(
            RuntimeError, r"Inner task failed: .*'echo'"
        ):
            my_pipeline()

    def test_ignore_upstream_failure_uses_input_defaults(self):
        local.init(
            local.SubprocessRunner(use_venv=False),
            pipeline_root=ROOT_FOR_TESTING,
            raise_on_error=False,
        )
        markers = os.path.abspath('markers')
        os.makedirs(markers)

        @dsl.component
        def fail_op() -> str:
            raise RuntimeError('failed intentionally')

        @dsl.component
        def fail_int() -> int:
            raise RuntimeError('failed intentionally')

        @dsl.component
        def ok_op() -> str:
            return 'ok'

        @dsl.component
        def record_default(markers: str, name: str, message: str = 'default'):
            import os

            with open(os.path.join(markers, name), 'w') as f:
                f.write(repr(message))

        @dsl.component
        def record_optional(
            markers: str, name: str, message: Optional[str] = None
        ):
            import os

            with open(os.path.join(markers, name), 'w') as f:
                f.write(repr(message))

        @dsl.component
        def record_optional_int(
            markers: str, name: str, number: Optional[int] = None
        ):
            import os

            with open(os.path.join(markers, name), 'w') as f:
                f.write(repr(number))

        @dsl.component
        def record_list(markers: str, name: str, xs: list = []):
            import os

            with open(os.path.join(markers, name), 'w') as f:
                f.write(repr(xs))

        @dsl.component
        def record_list_default(markers: str, name: str, xs: List[str] = ['d']):
            import os

            with open(os.path.join(markers, name), 'w') as f:
                f.write(repr(xs))

        @dsl.pipeline
        def nested(markers: str, message: Optional[str] = None):
            record_optional(markers=markers, name='nested', message=message)

        @dsl.pipeline
        def my_pipeline(markers: str):
            failed = fail_op()
            failed_int = fail_int()
            ok = ok_op()
            record_default(
                markers=markers, name='default', message=failed.output
            ).ignore_upstream_failure()
            record_optional(
                markers=markers, name='optional', message=failed.output
            ).ignore_upstream_failure()
            record_optional_int(
                markers=markers, name='optional_int', number=failed_int.output
            ).ignore_upstream_failure()
            record_list_default(
                markers=markers, name='list_default', xs=[failed.output, 'x']
            ).ignore_upstream_failure()
            nested(
                markers=markers, message=failed.output
            ).ignore_upstream_failure()
            # With several upstream tasks, the backend uses defaults once all
            # of them are final, as local upstream tasks always are.
            record_list(
                markers=markers, name='list', xs=[ok.output, failed.output]
            ).ignore_upstream_failure()

        my_pipeline(markers=markers)

        for name, expected in [
            ('default', "'default'"),
            ('optional', 'None'),
            ('optional_int', 'None'),
            ('list_default', "['d']"),
            ('nested', 'None'),
            ('list', '[]'),
        ]:
            with open(os.path.join(markers, name)) as f:
                self.assertEqual(f.read(), expected, name)

    @mock.patch('sys.stdout', new_callable=stdlib_io.StringIO)
    def test_unresolvable_input_fails_the_task(self, mock_stdout):

        @dsl.component
        def produce(out: dsl.OutputPath(str)):
            pass

        @dsl.component
        def consume(message: str) -> str:
            return message

        @dsl.component
        def consume_with_default(message: str = 'default') -> str:
            return message

        @dsl.pipeline
        def without_control_flow():
            consume(message=produce().outputs['out'])

        @dsl.pipeline
        def ignoring_upstream_failure():
            # A producer that succeeded without its output is still an error.
            consume_with_default(
                message=produce().outputs['out']
            ).ignore_upstream_failure()

        for pipeline, task_name in [
            (without_control_flow, 'consume'),
            (ignoring_upstream_failure, 'consume-with-default'),
        ]:
            with self.subTest(task_name):
                local.init(
                    local.SubprocessRunner(use_venv=False),
                    pipeline_root=ROOT_FOR_TESTING,
                    raise_on_error=False,
                )
                self.assertEqual(pipeline().outputs, {})
                self.assertIn(
                    f"Task \x1b[96m'{task_name}'\x1b[0m could not resolve its "
                    'inputs',
                    mock_stdout.getvalue(),
                )
                local.init(
                    local.SubprocessRunner(use_venv=False),
                    pipeline_root=ROOT_FOR_TESTING,
                    raise_on_error=True,
                )
                with self.assertRaisesRegex(
                    RuntimeError, f"Inner task failed: .*'{task_name}'"
                ):
                    pipeline()

    def test_failed_producer_output_does_not_resolve_from_enclosing_pipeline(
        self,
    ):
        local.init(
            local.SubprocessRunner(use_venv=False),
            pipeline_root=ROOT_FOR_TESTING,
            raise_on_error=False,
        )
        path = os.path.abspath('consumed')

        @dsl.component
        def emit(msg: str, fail: bool = False) -> str:
            if fail:
                raise RuntimeError('failed intentionally')
            return msg

        @dsl.component
        def consume(path: str, x: str = 'default'):
            with open(path, 'w') as f:
                f.write(x)

        @dsl.pipeline
        def inner(path: str):
            a = emit(msg='inner', fail=True)
            consume(path=path, x=a.output).ignore_upstream_failure()

        @dsl.pipeline
        def outer(path: str):
            e = emit(msg='outer')
            inner(path=path).after(e)

        outer(path=path)

        # The backend resolves the output among the inner pipeline's tasks.
        with open(path) as f:
            self.assertEqual(f.read(), 'default')

    def test_failed_nested_pipeline_keeps_produced_outputs(self):
        local.init(
            local.SubprocessRunner(use_venv=False),
            pipeline_root=ROOT_FOR_TESTING,
            raise_on_error=False,
        )
        path = os.path.abspath('consumed')

        @dsl.component
        def produce() -> str:
            return 'real'

        @dsl.component
        def fail_op():
            raise RuntimeError('failed intentionally')

        @dsl.component
        def consume(path: str, x: str = 'default'):
            with open(path, 'w') as f:
                f.write(x)

        @dsl.pipeline
        def inner() -> str:
            a = produce()
            fail_op().after(a)
            return a.output

        @dsl.pipeline
        def outer(path: str):
            consume(path=path, x=inner().output).ignore_upstream_failure()

        outer(path=path)

        with open(path) as f:
            self.assertEqual(f.read(), 'real')

    def test_failed_loop_keeps_outputs_of_iterations_that_produced_them(self):
        local.init(
            local.SubprocessRunner(use_venv=False),
            pipeline_root=ROOT_FOR_TESTING,
            raise_on_error=False,
        )
        markers = os.path.abspath('markers')
        os.makedirs(markers)

        @dsl.component
        def scale(x: int) -> int:
            if x == 2:
                raise ValueError('failed intentionally')
            return x * 10

        @dsl.component
        def record(path: str, values: List[int] = [-1]):
            with open(path, 'w') as f:
                f.write(repr(values))

        @dsl.pipeline
        def my_pipeline(xs: List[int], path: str):
            with dsl.ParallelFor(xs) as x:
                scaled = scale(x=x)
            record(
                path=path, values=dsl.Collected(scaled.output)
            ).ignore_upstream_failure()

        for xs, expected in [
            ([1, 2, 3], '[10, 30]'),
            # Missing only when no iteration produced the output.
            ([2], '[-1]'),
        ]:
            with self.subTest(xs=xs):
                path = os.path.join(markers, str(len(xs)))
                my_pipeline(xs=xs, path=path)
                with open(path) as f:
                    self.assertEqual(f.read(), expected)

    def test_unset_optional_int_input_reaches_component_as_none(self):
        local.init(
            local.SubprocessRunner(use_venv=False),
            pipeline_root=ROOT_FOR_TESTING,
        )

        @dsl.component
        def show(x: Optional[int] = None) -> str:
            return repr(x)

        @dsl.pipeline
        def my_pipeline() -> str:
            return show().output

        self.assertEqual(my_pipeline().output, 'None')

    def test_unset_optional_root_input_takes_nested_pipeline_default(self):
        local.init(
            local.SubprocessRunner(use_venv=False),
            pipeline_root=ROOT_FOR_TESTING,
        )

        @dsl.component
        def echo(value: str) -> str:
            return value

        @dsl.pipeline
        def inner(xs: List[str] = ['fallback']) -> List[str]:
            with dsl.ParallelFor(xs) as x:
                echoed = echo(value=x)
            return dsl.Collected(echoed.output)

        @dsl.pipeline
        def outer(xs: Optional[List[str]] = None) -> List[str]:
            return inner(xs=xs).output

        self.assertEqual(outer().output, ['fallback'])
        # An explicit empty list is a value, not an unset input.
        self.assertEqual(outer(xs=[]).output, [])

    def test_forwarded_unset_input_takes_nested_pipeline_default(self):
        local.init(
            local.SubprocessRunner(use_venv=False),
            pipeline_root=ROOT_FOR_TESTING,
        )

        @dsl.component
        def echo(x: Optional[str] = None) -> str:
            return str(x)

        @dsl.pipeline
        def inner(x: str = 'inner-default') -> str:
            return echo(x=x).output

        @dsl.pipeline
        def outer(x: Optional[str] = None) -> str:
            return inner(x=x).output

        self.assertEqual(outer().output, 'inner-default')
        self.assertEqual(outer(x='given').output, 'given')

    def test_unset_optional_artifact_input_is_left_out(self):
        local.init(
            local.SubprocessRunner(use_venv=False),
            pipeline_root=ROOT_FOR_TESTING,
        )

        @dsl.component
        def describe(model: Optional[Input[Model]] = None) -> str:
            return 'none' if model is None else model.metadata['name']

        @dsl.pipeline
        def inner(model: Optional[Input[Model]] = None) -> str:
            return describe(model=model).output

        @dsl.pipeline
        def outer() -> str:
            return inner().output

        # The plain DAG runner runs inner as the root, and the enhanced one
        # runs it nested.
        self.assertEqual(inner().output, 'none')
        self.assertEqual(outer().output, 'none')

    def test_unpassed_nested_pipeline_inputs_ignore_enclosing_inputs(self):
        local.init(
            local.SubprocessRunner(use_venv=False),
            pipeline_root=ROOT_FOR_TESTING,
        )

        @dsl.component
        def echo(a: str, x: Optional[str] = None) -> str:
            return f'{a}:{x}'

        @dsl.component
        def make_model(model: Output[Model]):
            model.metadata['name'] = 'outer'

        @dsl.component
        def describe(model: Optional[Input[Model]] = None) -> str:
            return 'none' if model is None else model.metadata['name']

        @dsl.pipeline
        def with_default(a: str, x: str = 'inner') -> str:
            return echo(a=a, x=x).output

        @dsl.pipeline
        def without_default(a: str, x: Optional[str] = None) -> str:
            return echo(a=a, x=x).output

        @dsl.pipeline
        def described(model: Optional[Input[Model]] = None) -> str:
            return describe(model=model).output

        @dsl.pipeline
        def middle(model: Input[Model], x: str) -> str:
            first = with_default(a=described().output)
            return without_default(a=first.output).output

        @dsl.pipeline
        def outer() -> str:
            return middle(model=make_model().outputs['model'], x='outer').output

        # Like the backend, an input that a nested pipeline isn't passed takes
        # its default or is unset, whatever the enclosing pipeline's inputs.
        self.assertEqual(outer().output, 'none:inner:None')

    @mock.patch('sys.stdout', new_callable=stdlib_io.StringIO)
    def test_unset_input_fails_groups_whose_body_does_not_run(
        self, mock_stdout
    ):
        local.init(
            local.SubprocessRunner(use_venv=False),
            pipeline_root=ROOT_FOR_TESTING,
            raise_on_error=True,
        )

        @dsl.component
        def record(markers: str, name: str, extra: Optional[str] = None):
            import os

            with open(os.path.join(markers, name), 'w') as f:
                f.write(str(extra))

        @dsl.pipeline
        def false_condition(
            markers: str, use_extra: bool = False, extra: Optional[str] = None
        ):
            with dsl.If(use_extra == True):
                record(markers=markers, name='condition', extra=extra)

        @dsl.pipeline
        def untaken_else(
            markers: str, use_extra: bool = False, extra: Optional[str] = None
        ):
            with dsl.If(use_extra == False):
                record(markers=markers, name='if')
            with dsl.Else():
                record(markers=markers, name='else', extra=extra)

        @dsl.pipeline
        def empty_loop(
            markers: str, xs: List[str], extra: Optional[str] = None
        ):
            with dsl.ParallelFor(xs):
                record(markers=markers, name='loop', extra=extra)

        # Like the backend's DAG driver, a group resolves all of its inputs
        # before its condition or items, so an unset input that its body
        # uses fails it even when the body doesn't run. The If/Else branches'
        # inputs are also inputs of their enclosing condition-branches group.
        for pipeline, arguments, failed_task, ran in [
            (false_condition, {}, 'condition-1', []),
            (untaken_else, {}, 'condition-branches-1', ['if']),
            (empty_loop, {'xs': []}, 'for-loop-1', []),
        ]:
            with self.subTest(pipeline.name):
                markers = os.path.abspath(pipeline.name)
                os.makedirs(markers)
                with self.assertRaisesRegex(
                    RuntimeError, f"Inner task failed: .*'{failed_task}'"
                ):
                    pipeline(markers=markers, **arguments)
                self.assertIn(
                    f"Task \x1b[96m'{failed_task}'\x1b[0m could not resolve "
                    'its inputs: Input pipelinechannel--extra is required, '
                    'but parent input extra is unset.',
                    mock_stdout.getvalue(),
                )
                self.assertEqual(os.listdir(markers), [])

                pipeline(markers=markers, extra='given', **arguments)
                self.assertEqual(sorted(os.listdir(markers)), ran)

    def test_groups_use_defaults_of_inputs_bound_to_unset_parent_inputs(self):
        local.init(
            local.SubprocessRunner(use_venv=False),
            pipeline_root=ROOT_FOR_TESTING,
            raise_on_error=True,
        )

        @dsl.component
        def record(markers: str, name: str):
            import os

            with open(os.path.join(markers, name), 'w') as f:
                f.write(name)

        @dsl.pipeline
        def condition_default(markers: str, x: Optional[int] = None):
            with dsl.If(x > 0):
                record(markers=markers, name='condition')

        @dsl.pipeline
        def loop_default(markers: str, xs: Optional[List[str]] = None):
            with dsl.ParallelFor(xs) as item:
                record(markers=markers, name=item)

        # The compiler doesn't give group inputs defaults, but an authored
        # spec can. Like the backend, a group evaluates its condition or
        # items against its resolved inputs, so an optional input bound to
        # an unset parent input takes its default.
        for pipeline, group, input_name, default, ran in [
            (
                condition_default,
                'comp-condition-1',
                'pipelinechannel--x',
                3,
                ['condition'],
            ),
            (
                loop_default,
                'comp-for-loop-1',
                'pipelinechannel--xs',
                ['yes'],
                ['yes'],
            ),
        ]:
            with self.subTest(pipeline.name):
                definition = pipeline.pipeline_spec.components[
                    group
                ].input_definitions.parameters[input_name]
                definition.is_optional = True
                json_format.ParseDict(default, definition.default_value)
                markers = os.path.abspath(pipeline.name)
                os.makedirs(markers)

                pipeline(markers=markers)

                self.assertEqual(os.listdir(markers), ran)

    def test_condition_evaluation_errors_fail_the_branches(self):
        local.init(
            local.SubprocessRunner(use_venv=False),
            pipeline_root=ROOT_FOR_TESTING,
            raise_on_error=True,
        )

        @dsl.component
        def record(markers: str, name: str):
            import os

            with open(os.path.join(markers, name), 'w') as f:
                f.write(name)

        @dsl.pipeline
        def my_pipeline(markers: str, value: int):
            with dsl.If(value > 0):
                record(markers=markers, name='if')
            with dsl.Else():
                record(markers=markers, name='else')

        # The backend holds the value as a float64, which rounds it to 2**63,
        # and cel-go's int() fails for that. So the If branch and the Else
        # branch, which negates its condition, fail instead of running.
        markers = os.path.abspath('overflow')
        os.makedirs(markers)
        with self.assertRaises(RuntimeError) as error:
            my_pipeline(markers=markers, value=9223372036854775807)
        self.assertIn("'condition-2'", str(error.exception))
        self.assertIn("'condition-3'", str(error.exception))
        self.assertEqual(os.listdir(markers), [])

        # The largest float64 below 2**63 converts.
        markers = os.path.abspath('in-range')
        os.makedirs(markers)
        my_pipeline(markers=markers, value=9223372036854774784)
        self.assertEqual(os.listdir(markers), ['if'])

    def test_non_string_output_compared_with_string_fails_the_branches(self):
        local.init(
            local.SubprocessRunner(use_venv=False),
            pipeline_root=ROOT_FOR_TESTING,
            raise_on_error=True,
        )

        @dsl.component
        def number() -> int:
            return 5

        @dsl.component
        def ratio() -> float:
            return 1.5

        @dsl.component
        def flag() -> bool:
            return True

        @dsl.component
        def record(markers: str, name: str):
            import os

            with open(os.path.join(markers, name), 'w') as f:
                f.write(name)

        @dsl.pipeline
        def int_not_equal(markers: str):
            with dsl.If(number().output != '5'):
                record(markers=markers, name='if')

        @dsl.pipeline
        def int_equal_with_else(markers: str):
            value = number().output
            with dsl.If(value == '5'):
                record(markers=markers, name='if')
            with dsl.Else():
                record(markers=markers, name='else')

        @dsl.pipeline
        def float_equal(markers: str):
            with dsl.If(ratio().output == '1.5'):
                record(markers=markers, name='if')

        @dsl.pipeline
        def bool_equal(markers: str):
            with dsl.If(flag().output == 'True'):
                record(markers=markers, name='if')

        # The compiler quotes the output in these conditions, which the
        # backend can't parse (#15342), so the branches fail instead of
        # running.
        for pipeline, failed_tasks in [
            (int_not_equal, ['condition-1']),
            (int_equal_with_else, ['condition-2', 'condition-3']),
            (float_equal, ['condition-1']),
            (bool_equal, ['condition-1']),
        ]:
            with self.subTest(pipeline.name):
                markers = os.path.abspath(pipeline.name)
                os.makedirs(markers)
                with self.assertRaises(RuntimeError) as error:
                    pipeline(markers=markers)
                for task_name in failed_tasks:
                    self.assertIn(f"'{task_name}'", str(error.exception))
                self.assertEqual(os.listdir(markers), [])

    def test_can_run_loaded_pipeline(self):
        local.init(local.SubprocessRunner(), pipeline_root=ROOT_FOR_TESTING)

        @dsl.component
        def identity(string: str) -> str:
            return string

        @dsl.pipeline
        def my_pipeline(string: str = 'text') -> str:
            t1 = identity(string=string)
            t2 = identity(string=t1.output)
            return t2.output

        my_pipeline_loaded = testing_utilities.compile_and_load_component(
            my_pipeline
        )

        task = my_pipeline_loaded(string='foo')
        self.assertEqual(task.output, 'foo')
        self.assert_output_dir_contents(1, 2)

    def test_all_param_io(self):
        local.init(local.SubprocessRunner(), pipeline_root=ROOT_FOR_TESTING)

        # tests all I/O types with:
        # - use of component args/defaults
        # - use of pipeline args/defaults
        # - passing pipeline args to first run component and not first run component
        # - passing args from pipeline param, upstream output, and constant
        # - pipeline surfacing outputs from last run component and not last run component

        @dsl.component
        def many_parameter_component(
            a_float: float,
            a_boolean: bool,
            a_dict: dict,
            a_string: str = 'default',
            an_integer: int = 12,
            a_list: list = ['item1', 'item2'],
        ) -> NamedTuple(
            'outputs',
            a_string=str,
            a_float=float,
            an_integer=int,
            a_boolean=bool,
            a_list=list,
            a_dict=dict,
        ):
            outputs = NamedTuple(
                'outputs',
                a_string=str,
                a_float=float,
                an_integer=int,
                a_boolean=bool,
                a_list=list,
                a_dict=dict,
            )
            return outputs(
                a_string=a_string,
                a_float=a_float,
                an_integer=an_integer,
                a_boolean=a_boolean,
                a_list=a_list,
                a_dict=a_dict,
            )

        @dsl.pipeline
        def my_pipeline(
            flt: float,
            boolean: bool,
            dictionary: dict = {'foo': 'bar'},
        ) -> NamedTuple(
            'outputs',
            another_string=str,
            another_float=float,
            another_integer=int,
            another_boolean=bool,
            another_list=list,
            another_dict=dict,
        ):

            t1 = many_parameter_component(
                a_float=flt,
                a_boolean=True,
                a_dict={'baz': 'bat'},
                an_integer=10,
            )
            t2 = many_parameter_component(
                a_float=t1.outputs['a_float'],
                a_dict=dictionary,
                a_boolean=boolean,
            )

            outputs = NamedTuple(
                'outputs',
                another_string=str,
                another_float=float,
                another_integer=int,
                another_boolean=bool,
                another_list=list,
                another_dict=dict,
            )
            return outputs(
                another_string=t1.outputs['a_string'],
                another_float=t1.outputs['a_float'],
                another_integer=t1.outputs['an_integer'],
                another_boolean=t2.outputs['a_boolean'],
                another_list=t2.outputs['a_list'],
                another_dict=t1.outputs['a_dict'],
            )

        task = my_pipeline(
            flt=2.718,
            boolean=False,
        )
        self.assertEqual(task.outputs['another_string'], 'default')
        self.assertEqual(task.outputs['another_float'], 2.718)
        self.assertEqual(task.outputs['another_integer'], 10)
        self.assertEqual(task.outputs['another_boolean'], False)
        self.assertEqual(task.outputs['another_list'], ['item1', 'item2'])
        self.assertEqual(task.outputs['another_dict'], {'baz': 'bat'})
        self.assert_output_dir_contents(1, 2)

    def test_artifact_io(self):
        local.init(local.SubprocessRunner(), pipeline_root=ROOT_FOR_TESTING)

        @dsl.component
        def make_dataset(content: str) -> Dataset:
            d = Dataset(uri=dsl.get_uri(), metadata={'framework': 'pandas'})
            with open(d.path, 'w') as f:
                f.write(content)
            return d

        @dsl.component
        def make_model(dataset: Input[Dataset], model: Output[Model]):
            with open(dataset.path) as f:
                content = f.read()
            with open(model.path, 'w') as f:
                f.write(content * 2)
            model.metadata['framework'] = 'tensorflow'
            model.metadata['dataset'] = dataset.metadata

        @dsl.pipeline
        def my_pipeline(content: str = 'string') -> Model:
            t1 = make_dataset(content=content)
            t2 = make_model(dataset=t1.output)
            return t2.outputs['model']

        task = my_pipeline(content='text')
        output_model = task.output
        self.assertIsInstance(output_model, Model)
        self.assertEqual(output_model.name, 'model')
        self.assertTrue(output_model.uri.endswith('/make-model/model'))
        self.assertEqual(
            output_model.metadata,
            {'framework': 'tensorflow', 'dataset': {'framework': 'pandas'}},
        )
        self.assert_output_dir_contents(1, 2)

    def test_notebook_component_local_exec(self):
        local.init(local.SubprocessRunner(), pipeline_root=ROOT_FOR_TESTING)

        import json as _json
        import os as _os
        import tempfile as _tempfile

        nb = {
            'cells': [
                {
                    'cell_type': 'code',
                    'execution_count': None,
                    'metadata': {'tags': ['parameters']},
                    'outputs': [],
                    'source': ['# parameters\n', "text='hello'\n"],
                },
                {
                    'cell_type': 'code',
                    'execution_count': None,
                    'metadata': {},
                    'outputs': [],
                    'source': [
                        'import os\n',
                        "os.makedirs('/tmp/kfp_nb_outputs', exist_ok=True)\n",
                        "with open('/tmp/kfp_nb_outputs/log.txt','w') as f: f.write(text)\n",
                    ],
                },
            ],
            'metadata': {
                'kernelspec': {
                    'display_name': 'Python 3',
                    'language': 'python',
                    'name': 'python3',
                },
                'language_info': {'name': 'python', 'version': '3.11'},
            },
            'nbformat': 4,
            'nbformat_minor': 5,
        }

        with _tempfile.TemporaryDirectory() as tmpdir:
            nb_path = _os.path.join(tmpdir, 'nb.ipynb')
            with open(nb_path, 'w', encoding='utf-8') as f:
                _json.dump(nb, f)

            @dsl.notebook_component(
                notebook_path=nb_path, kfp_package_path=_KFP_PACKAGE_PATH
            )
            def nb_comp(msg: str) -> str:
                dsl.run_notebook(text=msg)

                with open(
                    '/tmp/kfp_nb_outputs/log.txt', 'r', encoding='utf-8'
                ) as f:
                    return f.read()

            @dsl.pipeline
            def my_pipeline() -> str:
                comp_result = nb_comp(msg='hi')
                return comp_result.output

            result = my_pipeline()
            self.assertEqual(result.output, 'hi')

        self.assert_output_dir_contents(1, 1)

    def test_embedded_artifact_local_exec(self):
        local.init(local.SubprocessRunner(), pipeline_root=ROOT_FOR_TESTING)

        import os as _os
        import tempfile as _tempfile

        with _tempfile.TemporaryDirectory() as srcdir:
            with open(
                _os.path.join(srcdir, 'data.txt'), 'w', encoding='utf-8'
            ) as f:
                f.write('EMBED')

            @dsl.component(embedded_artifact_path=srcdir)
            def use_embed(cfg: dsl.EmbeddedInput[dsl.Dataset]) -> dsl.Dataset:
                out = dsl.Dataset(uri=dsl.get_uri('out'))
                import os
                import shutil

                shutil.copy(os.path.join(cfg.path, 'data.txt'), out.path)
                return out

            @dsl.pipeline
            def my_pipeline() -> dsl.Dataset:
                return use_embed().output

            task = my_pipeline()
            out_ds = task.output
            with open(out_ds.path, 'r', encoding='utf-8') as f:
                self.assertEqual(f.read(), 'EMBED')
            self.assert_output_dir_contents(1, 1)

    def test_notebook_component_invalid_notebook_raises(self):
        local.init(
            local.SubprocessRunner(),
            pipeline_root=ROOT_FOR_TESTING,
            raise_on_error=True,
        )

        import os as _os
        import tempfile as _tempfile

        tmpdir = _tempfile.mkdtemp()
        bad_nb = _os.path.join(tmpdir, 'bad.ipynb')
        with open(bad_nb, 'w', encoding='utf-8') as f:
            f.write('not a json')

        @dsl.notebook_component(
            notebook_path=bad_nb,
        )
        def nb_comp():
            dsl.run_notebook()

        @dsl.pipeline
        def my_pipeline():
            nb_comp()

        with self.assertRaises(RuntimeError):
            my_pipeline()

    def test_input_artifact_constant_not_permitted(self):
        local.init(local.SubprocessRunner(), pipeline_root=ROOT_FOR_TESTING)

        @dsl.component
        def print_model(model: Input[Model]):
            print(model.name)
            print(model.uri)
            print(model.metadata)

        with self.assertRaisesRegex(
            ValueError,
            r"Input artifacts are not supported\. Got input artifact of type 'Model'\.",
        ):

            @dsl.pipeline
            def my_pipeline():
                print_model(model=dsl.Model(name='model', uri='/foo/bar/model'))

    def test_importer(self):
        local.init(local.SubprocessRunner(), pipeline_root=ROOT_FOR_TESTING)

        @dsl.component
        def artifact_printer(a: Dataset):
            print(a)

        @dsl.component
        def identity(string: str) -> str:
            return string

        @dsl.pipeline
        def my_pipeline(greeting: str) -> Dataset:
            world_op = identity(string='world')
            message_op = identity(string='message')
            imp_op = dsl.importer(
                artifact_uri='/local/path/to/dataset',
                artifact_class=Dataset,
                metadata={
                    message_op.output: [greeting, world_op.output],
                },
            )
            artifact_printer(a=imp_op.outputs['artifact'])
            return imp_op.outputs['artifact']

        task = my_pipeline(greeting='hello')
        output_model = task.output
        self.assertIsInstance(output_model, Dataset)
        self.assertEqual(output_model.name, 'artifact')
        self.assertEqual(output_model.uri, '/local/path/to/dataset')
        self.assertEqual(
            output_model.metadata,
            {
                'message': ['hello', 'world'],
            },
        )
        # importer doesn't have an output directory
        self.assert_output_dir_contents(1, 3)

    def test_pipeline_in_pipeline_simple(self):
        local.init(local.SubprocessRunner(), pipeline_root=ROOT_FOR_TESTING)

        @dsl.component
        def identity(string: str) -> str:
            return string

        @dsl.pipeline
        def inner_pipeline() -> str:
            return identity(string='foo').output

        @dsl.pipeline
        def my_pipeline() -> str:
            return inner_pipeline().output

        task = my_pipeline()
        self.assertEqual(task.output, 'foo')
        self.assert_output_dir_contents(1, 1)

    def test_pipeline_in_pipeline_complex(self):
        local.init(local.SubprocessRunner(), pipeline_root=ROOT_FOR_TESTING)

        @dsl.component
        def square(x: float) -> float:
            return x**2

        @dsl.component
        def add(x: float, y: float) -> float:
            return x + y

        @dsl.component
        def square_root(x: float) -> float:
            return x**0.5

        @dsl.component
        def convert_to_artifact(val: float) -> Dataset:
            dataset = Dataset(name='dataset', uri=dsl.get_uri())
            with open(dataset.path, 'w') as f:
                f.write(str(val))

        @dsl.component
        def convert_from_artifact(dataset: Dataset) -> float:
            with open(dataset.path) as f:
                return float(f.read())

        @dsl.pipeline
        def square_and_sum(a: float, b: float) -> Dataset:
            a_sq_task = square(x=a)
            b_sq_task = square(x=b)
            add_task = add(x=a_sq_task.output, y=b_sq_task.output)
            return convert_to_artifact(val=add_task.output).output

        @dsl.pipeline
        def pythagorean(a: float = 1.2, b: float = 1.2) -> float:
            sq_and_sum_task = square_and_sum(a=a, b=b)
            make_float_task = convert_from_artifact(
                dataset=sq_and_sum_task.output
            )
            return square_root(x=make_float_task.output).output

        @dsl.pipeline
        def pythagorean_then_add(
            side: float,
            addend: float = 42.24,
        ) -> float:
            t = pythagorean(a=side, b=1.2)
            return add(x=t.output, y=addend).output

        task = pythagorean_then_add(side=2.2)
        self.assertAlmostEqual(task.output, 44.745992817228334)
        self.assert_output_dir_contents(1, 7)

    def test_parallel_for_supported(self):
        # Use use_venv=False to avoid pip race conditions when installing
        # packages in parallel virtual environments
        local.init(
            local.SubprocessRunner(use_venv=False),
            pipeline_root=ROOT_FOR_TESTING,
        )

        @dsl.component
        def pass_op():
            pass

        @dsl.pipeline
        def my_pipeline():
            with dsl.ParallelFor([1, 2, 3]):
                pass_op()

        # Should now execute successfully with enhanced orchestrator
        task = my_pipeline()
        self.assertIsInstance(task, pipeline_task.PipelineTask)
        # ParallelFor detection should route to enhanced orchestrator
        # and execute tasks in parallel

    def test_parallel_for_uses_iterator_policy_parallelism_limit(self):
        local.init(
            local.SubprocessRunner(use_venv=False),
            pipeline_root=ROOT_FOR_TESTING,
        )

        @dsl.component
        def pass_op():
            pass

        @dsl.pipeline
        def my_pipeline():
            with dsl.ParallelFor([1, 2, 3], parallelism=1):
                pass_op()

        from kfp.local.orchestrator import enhanced_dag_orchestrator

        captured_parallelism_limits = []
        original_execute_parallel_tasks = (
            enhanced_dag_orchestrator.ParallelExecutor.execute_parallel_tasks
        )

        def wrapped_execute_parallel_tasks(self, *args, **kwargs):
            captured_parallelism_limits.append(
                kwargs.get('parallelism_limit', 0)
            )
            return original_execute_parallel_tasks(self, *args, **kwargs)

        with mock.patch.object(
            enhanced_dag_orchestrator.ParallelExecutor,
            'execute_parallel_tasks',
            new=wrapped_execute_parallel_tasks,
        ):
            task = my_pipeline()

        self.assertIsInstance(task, pipeline_task.PipelineTask)
        self.assertEqual(captured_parallelism_limits, [1])

    def test_parallel_for_with_venv(self):
        # Use use_venv=True with pip installation serialization enabled
        # This test demonstrates the fix for pip race conditions
        local.init(
            local.SubprocessRunner(
                use_venv=True,
                serialize_pip_installs=True,  # Enable serialization to prevent race conditions
            ),
            pipeline_root=ROOT_FOR_TESTING,
        )

        @dsl.component(
            packages_to_install=[testing_utilities.NUMPY_PACKAGE_SPEC]
        )
        def package_using_op() -> List[int]:
            import numpy as np

            return np.array([1, 2, 3]).tolist()

        @dsl.pipeline
        def my_pipeline():
            # Use more parallel tasks to increase chance of race condition
            with dsl.ParallelFor([1, 2, 3, 4, 5, 6, 7, 8]):
                package_using_op()

        # This test now passes reliably with pip installation serialization
        task = my_pipeline()
        self.assertIsInstance(task, pipeline_task.PipelineTask)

    def test_parallel_for_with_venv_race_condition(self):
        # Use use_venv=True to demonstrate pip race conditions when installing
        # packages in parallel virtual environments
        local.init(
            local.SubprocessRunner(
                use_venv=True,
                serialize_pip_installs=True,  # Enable serialization to prevent race conditions
            ),
            pipeline_root=ROOT_FOR_TESTING,
        )

        @dsl.component(
            packages_to_install=[testing_utilities.NUMPY_PACKAGE_SPEC]
        )
        def package_using_op() -> List[int]:
            import numpy as np

            return np.array([1, 2, 3]).tolist()

        @dsl.pipeline
        def my_pipeline():
            # Use more parallel tasks to increase chance of race condition
            with dsl.ParallelFor([1, 2, 3, 4, 5, 6, 7, 8]):
                package_using_op()

        # This test now passes reliably with pip installation serialization
        task = my_pipeline()
        self.assertIsInstance(task, pipeline_task.PipelineTask)

    def test_parallel_for_with_max_concurrent_pip_installs(self):
        # Use use_venv=True with pip installation serialization enabled
        local.init(
            local.SubprocessRunner(
                use_venv=True,
                serialize_pip_installs=False,  # Allow concurrent installs
                max_concurrent_pip_installs=2,  # But limit to 2 concurrent
            ),
            pipeline_root=ROOT_FOR_TESTING,
            raise_on_error=False,
        )

        # Use packages that require installation to demonstrate serialization
        @dsl.component(packages_to_install=['requests==2.28.2'])
        def network_task(url: str) -> str:
            # Simple task that imports requests but doesn't make actual network calls
            return f'Would fetch from {url}'

        @dsl.pipeline
        def my_pipeline():
            # Use parallel tasks that will install packages concurrently
            urls = ['http://example.com/' + str(i) for i in range(4)]
            with dsl.ParallelFor(urls) as url:
                network_task(url=url)

        # This should work reliably with concurrent pip installations
        task = my_pipeline()
        self.assertIsInstance(task, pipeline_task.PipelineTask)

        # Check concurrent execution stats
        from kfp.local.pip_install_manager import pip_install_manager

        stats = pip_install_manager.get_stats()
        self.assertLessEqual(
            stats['concurrent_peak'], 2
        )  # Should respect max concurrent limit

    def test_condition_supported(self):
        local.init(local.SubprocessRunner(), pipeline_root=ROOT_FOR_TESTING)

        @dsl.component
        def pass_op():
            pass

        @dsl.pipeline
        def my_pipeline(x: str):
            with dsl.Condition(x == 'foo'):
                pass_op()

        # Should now execute successfully with enhanced orchestrator
        task = my_pipeline(x='bar')
        self.assertIsInstance(task, pipeline_task.PipelineTask)
        # Condition detection should route to enhanced orchestrator
        # and evaluate the condition (false in this case, so task is skipped)

    @mock.patch('sys.stdout', new_callable=stdlib_io.StringIO)
    def test_fails_with_raise_on_error_true(self, mock_stdout):
        local.init(local.SubprocessRunner(), raise_on_error=True)

        @dsl.component
        def raise_component():
            raise Exception('Error from raise_component.')

        @dsl.pipeline
        def my_pipeline():
            raise_component()

        with self.assertRaisesRegex(
            RuntimeError,
            r'Pipeline \x1b\[95m\'my-pipeline\'\x1b\[0m finished with status \x1b\[91mFAILURE\x1b\[0m\. Inner task failed: \x1b\[96m\'raise-component\'\x1b\[0m\.',
        ):
            my_pipeline()

        logged_output = mock_stdout.getvalue()
        # Logs should:
        # - log task failure trace
        # - log pipeline failure
        # - indicate which task the failure came from
        self.assertRegex(
            logged_output,
            r"raise Exception\('Error from raise_component\.'\)",
        )

    @mock.patch('sys.stdout', new_callable=stdlib_io.StringIO)
    def test_single_nested_fails_with_raise_on_error_true(self, mock_stdout):
        local.init(local.SubprocessRunner(), raise_on_error=True)

        @dsl.component
        def fail():
            raise Exception('Nested failure!')

        @dsl.pipeline
        def inner_pipeline():
            fail()

        @dsl.pipeline
        def my_pipeline():
            inner_pipeline()

        with self.assertRaisesRegex(
            RuntimeError,
            r'Pipeline \x1b\[95m\'my-pipeline\'\x1b\[0m finished with status \x1b\[91mFAILURE\x1b\[0m\. Inner task failed: \x1b\[96m\'fail\'\x1b\[0m inside \x1b\[96m\'inner-pipeline\'\x1b\[0m\.',
        ):
            my_pipeline()

        logged_output = mock_stdout.getvalue()
        self.assertRegex(
            logged_output,
            r"raise Exception\('Nested failure!'\)",
        )

    @mock.patch('sys.stdout', new_callable=stdlib_io.StringIO)
    def test_deeply_nested_fails_with_raise_on_error_true(self, mock_stdout):
        local.init(local.SubprocessRunner(), raise_on_error=True)

        @dsl.component
        def fail():
            raise Exception('Nested failure!')

        @dsl.pipeline
        def deep_pipeline():
            fail()

        @dsl.pipeline
        def mid_pipeline():
            deep_pipeline()

        @dsl.pipeline
        def outer_pipeline():
            mid_pipeline()

        with self.assertRaisesRegex(
            RuntimeError,
            r'Pipeline \x1b\[95m\'outer-pipeline\'\x1b\[0m finished with status \x1b\[91mFAILURE\x1b\[0m\. Inner task failed: \x1b\[96m\'fail\'\x1b\[0m\ inside \x1b\[96m\'deep-pipeline\'\x1b\[0m inside \x1b\[96m\'mid-pipeline\'\x1b\[0m\.',
        ):
            outer_pipeline()

        logged_output = mock_stdout.getvalue()
        self.assertRegex(
            logged_output,
            r"raise Exception\('Nested failure!'\)",
        )

    @mock.patch('sys.stdout', new_callable=stdlib_io.StringIO)
    def test_fails_with_raise_on_error_false(self, mock_stdout):
        local.init(local.SubprocessRunner(), raise_on_error=False)

        @dsl.component
        def raise_component():
            raise Exception('Error from raise_component.')

        @dsl.pipeline
        def my_pipeline():
            raise_component()

        task = my_pipeline()
        logged_output = mock_stdout.getvalue()
        # Logs should:
        # - log task failure trace
        # - log pipeline failure
        # - indicate which task the failure came from
        self.assertRegex(
            logged_output,
            r"raise Exception\('Error from raise_component\.'\)",
        )
        self.assertRegex(
            logged_output,
            r"ERROR - Task \x1b\[96m'raise-component'\x1b\[0m finished with status \x1b\[91mFAILURE\x1b\[0m\n",
        )
        self.assertRegex(
            logged_output,
            r"ERROR - Pipeline \x1b\[95m'my-pipeline'\x1b\[0m finished with status \x1b\[91mFAILURE\x1b\[0m\. Inner task failed: \x1b\[96m'raise-component'\x1b\[0m\.\n",
        )
        self.assertEqual(task.outputs, {})

    @mock.patch('sys.stdout', new_callable=stdlib_io.StringIO)
    def test_single_nested_fails_with_raise_on_error_false(self, mock_stdout):
        local.init(local.SubprocessRunner(), raise_on_error=False)

        @dsl.component
        def fail():
            raise Exception('Nested failure!')

        @dsl.pipeline
        def inner_pipeline():
            fail()

        @dsl.pipeline
        def my_pipeline():
            inner_pipeline()

        task = my_pipeline()
        logged_output = mock_stdout.getvalue()
        # Logs should:
        # - log task failure trace
        # - log pipeline failure
        # - indicate which task the failure came from
        self.assertRegex(
            logged_output,
            r"raise Exception\('Nested failure!'\)",
        )
        self.assertRegex(
            logged_output,
            r"ERROR - Task \x1b\[96m'fail'\x1b\[0m finished with status \x1b\[91mFAILURE\x1b\[0m\n",
        )
        self.assertRegex(
            logged_output,
            r'ERROR - Pipeline \x1b\[95m\'my-pipeline\'\x1b\[0m finished with status \x1b\[91mFAILURE\x1b\[0m. Inner task failed: \x1b\[96m\'fail\'\x1b\[0m inside \x1b\[96m\'inner-pipeline\'\x1b\[0m.\n',
        )
        self.assertEqual(task.outputs, {})

    @mock.patch('sys.stdout', new_callable=stdlib_io.StringIO)
    def test_deeply_nested_fails_with_raise_on_error_false(self, mock_stdout):
        local.init(local.SubprocessRunner(), raise_on_error=False)

        @dsl.component
        def fail():
            raise Exception('Nested failure!')

        @dsl.pipeline
        def deep_pipeline():
            fail()

        @dsl.pipeline
        def mid_pipeline():
            deep_pipeline()

        @dsl.pipeline
        def outer_pipeline():
            mid_pipeline()

        task = outer_pipeline()
        logged_output = mock_stdout.getvalue()
        # Logs should:
        # - log task failure trace
        # - log pipeline failure
        # - indicate which task the failure came from
        self.assertRegex(
            logged_output,
            r"raise Exception\('Nested failure!'\)",
        )
        self.assertRegex(
            logged_output,
            r"ERROR - Task \x1b\[96m'fail'\x1b\[0m finished with status \x1b\[91mFAILURE\x1b\[0m\n",
        )
        self.assertRegex(
            logged_output,
            r"ERROR - Pipeline \x1b\[95m'outer-pipeline'\x1b\[0m finished with status \x1b\[91mFAILURE\x1b\[0m\. Inner task failed: \x1b\[96m'fail'\x1b\[0m inside \x1b\[96m'deep-pipeline'\x1b\[0m inside \x1b\[96m'mid-pipeline'\x1b\[0m\.\n",
        )
        self.assertEqual(task.outputs, {})

    def test_fstring_python_component(self):
        local.init(runner=local.SubprocessRunner())

        @dsl.component
        def identity(string: str) -> str:
            return string

        @dsl.pipeline
        def my_pipeline(string: str = 'baz') -> str:
            op1 = identity(string=f'bar-{string}')
            op2 = identity(string=f'foo-{op1.output}')
            return op2.output

        task = my_pipeline()
        self.assertEqual(task.output, 'foo-bar-baz')

    def test_workspace_functionality(self):
        import tempfile

        # Create temporary directory for workspace
        with tempfile.TemporaryDirectory() as temp_dir:
            workspace_root = os.path.join(temp_dir, 'workspace')
            os.makedirs(workspace_root, exist_ok=True)

            local.init(
                local.SubprocessRunner(),
                pipeline_root=ROOT_FOR_TESTING,
                workspace_root=workspace_root,
            )

            @dsl.component
            def write_to_workspace(text: str, workspace_path: str) -> str:
                import os

                output_file = os.path.join(workspace_path, 'output.txt')
                with open(output_file, 'w') as f:
                    f.write(text)
                return output_file

            @dsl.component
            def read_from_workspace(file_path: str) -> str:
                with open(file_path, 'r') as f:
                    return f.read()

            @dsl.pipeline(
                pipeline_config=dsl.PipelineConfig(
                    workspace=dsl.WorkspaceConfig(size='1Gi')
                )
            )
            def my_pipeline(text: str = 'Hello workspace!') -> str:
                # Write to workspace
                write_task = write_to_workspace(
                    text=text, workspace_path=dsl.WORKSPACE_PATH_PLACEHOLDER
                )

                # Read from workspace
                read_task = read_from_workspace(file_path=write_task.output)

                return read_task.output

            task = my_pipeline(text='Test workspace functionality!')
            self.assertEqual(task.output, 'Test workspace functionality!')
            self.assert_output_dir_contents(1, 2)

    def test_lists_replace_workspace_path(self):
        import tempfile

        with tempfile.TemporaryDirectory() as workspace_root:
            local.init(
                local.SubprocessRunner(),
                pipeline_root=ROOT_FOR_TESTING,
                workspace_root=workspace_root,
            )

            @dsl.component
            def first_path(
                paths: List[str] = [dsl.WORKSPACE_PATH_PLACEHOLDER + '/model'],
            ) -> str:
                return paths[0]

            @dsl.pipeline(
                pipeline_config=dsl.PipelineConfig(
                    workspace=dsl.WorkspaceConfig(size='1Gi')
                )
            )
            def omitted_default() -> str:
                return first_path().output

            @dsl.pipeline(
                pipeline_config=dsl.PipelineConfig(
                    workspace=dsl.WorkspaceConfig(size='1Gi')
                )
            )
            def static_list(name: str = 'other') -> str:
                return first_path(
                    paths=[dsl.WORKSPACE_PATH_PLACEHOLDER + '/model', name]
                ).output

            for pipeline in [omitted_default, static_list]:
                with self.subTest(pipeline=pipeline.name):
                    self.assertEqual(
                        pipeline().output, os.path.join(workspace_root, 'model')
                    )

    def test_lists_expand_only_authored_workspace_paths(self):
        import tempfile

        workspace_config = dsl.PipelineConfig(
            workspace=dsl.WorkspaceConfig(size='1Gi')
        )

        @dsl.component
        def read(paths: List[str]) -> str:
            with open(paths[0]) as f:
                return f.read()

        @dsl.component
        def echo(values: list) -> list:
            return values

        @dsl.pipeline(pipeline_config=workspace_config)
        def constant_list() -> str:
            return read(paths=['/kfp-workspace/file']).output

        @dsl.pipeline(pipeline_config=workspace_config)
        def static_list(name: str = 'other') -> str:
            return read(paths=['/kfp-workspace/file', name]).output

        @dsl.pipeline
        def inner(path: str, name: str) -> str:
            return read(paths=[path, name]).output

        @dsl.pipeline(pipeline_config=workspace_config)
        def nested_string(name: str = 'other') -> str:
            return inner(
                path=dsl.WORKSPACE_PATH_PLACEHOLDER + '/file', name=name
            ).output

        @dsl.pipeline
        def forwarded(values: list) -> list:
            return echo(values=values).output

        @dsl.component
        def check(values: list):
            # Built at run time, so that it isn't a placeholder in the command.
            assert values == ['{{' + '$.workspace_path}}/file'], values

        @dsl.pipeline
        def looped(batches: List[list]):
            with dsl.ParallelFor(batches) as batch:
                check(values=batch)

        # The name starts like the mount path, as the default workspace's does.
        with tempfile.TemporaryDirectory(
            prefix='kfp-workspace-'
        ) as workspace_root:
            local.init(
                local.SubprocessRunner(),
                pipeline_root=ROOT_FOR_TESTING,
                workspace_root=workspace_root,
            )
            for pipeline in [constant_list, static_list, nested_string]:
                with self.subTest(pipeline=pipeline.name):
                    # Each run removes the workspace when it ends.
                    os.makedirs(workspace_root, exist_ok=True)
                    with open(os.path.join(workspace_root, 'file'), 'w') as f:
                        f.write('content')
                    self.assertEqual(pipeline().output, 'content')

            # The backend passes runtime values on unchanged.
            values = [
                dsl.WORKSPACE_PATH_PLACEHOLDER + '/file',
                '/kfp-workspace/file',
            ]
            self.assertEqual(forwarded(values=values).output, values)
            looped(batches=[[dsl.WORKSPACE_PATH_PLACEHOLDER + '/file']])

    def test_docker_runner_workspace_functionality(self):
        import tempfile

        # Create temporary directory for workspace
        with tempfile.TemporaryDirectory() as temp_dir:
            workspace_root = os.path.join(temp_dir, 'workspace')
            os.makedirs(workspace_root, exist_ok=True)

            # Test that DockerRunner can be initialized with workspace
            local.init(
                local.DockerRunner(),
                pipeline_root=ROOT_FOR_TESTING,
                workspace_root=workspace_root,
            )

            # Verify that the workspace is properly configured
            self.assertEqual(
                local.config.LocalExecutionConfig.instance.workspace_root,
                workspace_root,
            )
            self.assertEqual(
                type(local.config.LocalExecutionConfig.instance.runner),
                local.DockerRunner,
            )

    def test_user_provided_workspace_is_not_deleted(self):
        import tempfile

        with tempfile.TemporaryDirectory() as temp_dir:
            workspace_root = os.path.join(temp_dir, 'workspace')
            os.makedirs(workspace_root)
            existing_file = os.path.join(workspace_root, 'notes.txt')
            with open(existing_file, 'w') as f:
                f.write('keep me')

            local.init(
                local.SubprocessRunner(use_venv=False),
                pipeline_root=ROOT_FOR_TESTING,
                workspace_root=workspace_root,
            )

            @dsl.component
            def identity(string: str) -> str:
                return string

            @dsl.pipeline
            def my_pipeline() -> str:
                return identity(string='foo').output

            my_pipeline()

            self.assertTrue(os.path.exists(workspace_root))
            self.assertTrue(os.path.exists(existing_file))

    def test_temporary_workspace_is_deleted(self):
        local.init(
            local.SubprocessRunner(use_venv=False),
            pipeline_root=ROOT_FOR_TESTING,
        )
        workspace_root = (
            local.config.LocalExecutionConfig.instance.workspace_root
        )
        self.assertTrue(os.path.exists(workspace_root))

        @dsl.component
        def identity(string: str) -> str:
            return string

        @dsl.pipeline
        def my_pipeline() -> str:
            return identity(string='foo').output

        my_pipeline()

        self.assertFalse(os.path.exists(workspace_root))


class TestFstringContainerComponent(
    testing_utilities.LocalRunnerEnvironmentTestCase
):
    @classmethod
    def setUpClass(cls):
        from kfp.local import subprocess_task_handler

        # Temporarily removing these these validation calls is useful hack to
        # test a ContainerComponent outside of a container.
        # We do this here because we only want to test the very specific
        # f-string logic in container components without the presence of
        # Docker in the test environment.
        cls.original_validate_image = (
            subprocess_task_handler.SubprocessTaskHandler.validate_image
        )
        subprocess_task_handler.SubprocessTaskHandler.validate_image = (
            lambda slf, image: None
        )

        cls.original_validate_not_container_component = subprocess_task_handler.SubprocessTaskHandler.validate_not_container_component
        subprocess_task_handler.SubprocessTaskHandler.validate_not_container_component = (
            lambda slf, full_command: None
        )

        cls.original_validate_not_containerized_python_component = subprocess_task_handler.SubprocessTaskHandler.validate_not_containerized_python_component
        subprocess_task_handler.SubprocessTaskHandler.validate_not_containerized_python_component = (
            lambda slf, full_command: None
        )

    @classmethod
    def tearDownClass(cls):
        from kfp.local import subprocess_task_handler

        subprocess_task_handler.SubprocessTaskHandler.validate_image = (
            cls.original_validate_image
        )
        subprocess_task_handler.SubprocessTaskHandler.validate_not_container_component = cls.original_validate_not_container_component
        subprocess_task_handler.SubprocessTaskHandler.validate_not_containerized_python_component = cls.original_validate_not_containerized_python_component

    def test_fstring_container_component(self):
        local.init(runner=local.SubprocessRunner())

        @dsl.container_component
        def identity_container(string: str, outpath: dsl.OutputPath(str)):
            return dsl.ContainerSpec(
                image='alpine',
                command=[
                    'sh',
                    '-c',
                    f"""mkdir -p $(dirname {outpath}) && printf '%s' {string} > {outpath}""",
                ],
            )

        @dsl.pipeline
        def my_pipeline(string: str = 'baz') -> str:
            op1 = identity_container(string=f'bar-{string}')
            op2 = identity_container(string=f'foo-{op1.output}')
            return op2.output

        task = my_pipeline()
        self.assertEqual(task.output, 'foo-bar-baz')


if __name__ == '__main__':
    unittest.main()
