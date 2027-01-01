# Copyright 2020-2022 The Kubeflow Authors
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

import collections
import enum
import json
import os
import re
import subprocess
import tempfile
import textwrap
import types
import unittest
import warnings
from typing import Any, Dict, List, Literal, NamedTuple, Optional
from unittest import mock

import yaml
from absl.testing import parameterized
from click import testing
from google.protobuf import json_format

import kfp
from kfp import components, dsl
from kfp.cli import cli
from kfp.compiler import compiler, compiler_utils
from kfp.compiler.compiler_utils import KubernetesManifestOptions
from kfp.dsl import (
    Artifact,
    ContainerSpec,
    Dataset,
    Input,
    Model,
    Output,
    OutputPath,
    PipelineTaskFinalStatus,
    graph_component,
    pipeline_context,
    pipeline_task,
    placeholders,
    tasks_group,
    yaml_component,
)
from kfp.dsl.pipeline_config import (
    KubernetesWorkspaceConfig,
    PipelineConfig,
    WorkspaceConfig,
)
from kfp.dsl.types import type_utils
from kfp.pipeline_spec import pipeline_spec_pb2


@dsl.container_component
def valid_producer_component_sample(
    output_model: dsl.Output[dsl.Model],
    output_value: dsl.OutputPath(int),
    input_param: str,
):
    return dsl.ContainerSpec(
        image='gcr.io/my-project/my-image:tag',
        args=[input_param, output_model.path, output_value],
    )


VALID_PRODUCER_COMPONENT_SAMPLE = valid_producer_component_sample

### components used throughout tests ###


@dsl.component
def flip_coin() -> str:
    import random

    return 'heads' if random.randint(0, 1) == 0 else 'tails'


@dsl.component
def print_and_return(text: str) -> str:
    print(text)
    return text


@dsl.component
def roll_three_sided_die() -> str:
    import random

    val = random.randint(0, 2)

    if val == 0:
        return 'heads'
    elif val == 1:
        return 'tails'
    else:
        return 'draw'


@dsl.component
def int_zero_through_three() -> int:
    import random

    return random.randint(0, 3)


@dsl.component
def print_op(message: str):
    print(message)


@dsl.component
def producer_op() -> str:
    return 'a'


@dsl.component
def dummy_op(msg: str = ''):
    pass


@dsl.component
def hello_world(text: str) -> str:
    """Hello world component."""
    return text


@dsl.component
def add(nums: List[int]) -> int:
    return sum(nums)


@dsl.component
def comp():
    pass


@dsl.component
def return_1() -> int:
    return 1


@dsl.component
def args_generator_op() -> List[Dict[str, str]]:
    return [{'A_a': '1', 'B_b': '2'}, {'A_a': '10', 'B_b': '20'}]


@dsl.component
def my_comp(string: str, model: bool) -> str:
    return string


@dsl.component
def print_hello():
    print('hello')


@dsl.component
def cleanup():
    print('cleanup')


@dsl.component
def double(num: int) -> int:
    return 2 * num


@dsl.component
def print_and_return_as_artifact(text: str, a: Output[Artifact]):
    print(text)
    with open(a.path, 'w') as f:
        f.write(text)


@dsl.component
def print_and_return_with_output_key(text: str, output_key: OutputPath(str)):
    print(text)
    with open(output_key, 'w') as f:
        f.write(text)


@dsl.component
def print_artifact(a: Input[Artifact]):
    with open(a.path) as f:
        print(f.read())


###########


class TestCompilePipeline(parameterized.TestCase):
    def test_can_use_dsl_attribute_on_kfp(self):

        @kfp.dsl.pipeline
        def my_pipeline(string: str = 'string'):
            op1 = print_and_return(text=string)

        with tempfile.TemporaryDirectory() as tmpdir:
            compiler.Compiler().compile(
                pipeline_func=my_pipeline,
                package_path=os.path.join(tmpdir, 'pipeline.yaml'),
            )

    def test_compile_simple_pipeline(self):
        with tempfile.TemporaryDirectory() as tmpdir:

            @dsl.container_component
            def producer_op(
                output_model: dsl.Output[dsl.Model],
                output_value: dsl.OutputPath(int),
                input_param: str,
            ):
                return dsl.ContainerSpec(
                    image='gcr.io/my-project/my-image:tag',
                    args=[input_param, output_model.path, output_value],
                )

            @dsl.container_component
            def consumer_op(
                input_model: dsl.Input[dsl.Model], input_value: int
            ):
                return dsl.ContainerSpec(
                    image='gcr.io/my-project/my-image:tag',
                    args=[input_model.path, input_value],
                )

            @dsl.pipeline(name='test-pipeline')
            def simple_pipeline(pipeline_input: str = 'Hello KFP!'):
                producer = producer_op(input_param=pipeline_input)
                consumer = consumer_op(
                    input_model=producer.outputs['output_model'],
                    input_value=producer.outputs['output_value'],
                )

            target_file = os.path.join(tmpdir, 'result.yaml')

            compiler.Compiler().compile(
                pipeline_func=simple_pipeline, package_path=target_file
            )

            self.assertTrue(os.path.exists(target_file))
            with open(target_file, 'r') as f:
                f.read()

    def test_compile_pipeline_with_bool(self):

        with tempfile.TemporaryDirectory() as tmpdir:

            @dsl.container_component
            def predict_op(generate_explanation: bool = False):
                return dsl.ContainerSpec(
                    image='gcr.io/my-project/my-image:tag',
                    args=[generate_explanation],
                )

            @dsl.pipeline(name='test-boolean-pipeline')
            def simple_pipeline():
                predict_op(generate_explanation=True)

            target_json_file = os.path.join(tmpdir, 'result.yaml')
            compiler.Compiler().compile(
                pipeline_func=simple_pipeline, package_path=target_json_file
            )

            self.assertTrue(os.path.exists(target_json_file))
            with open(target_json_file, 'r') as f:
                f.read()

    def test_compile_pipeline_with_misused_inputvalue_should_raise_error(self):

        @dsl.container_component
        def upstream_op(model: dsl.Output[dsl.Model]):
            return dsl.ContainerSpec(
                image='dummy',
                args=[model.path],
            )

        @dsl.container_component
        def downstream_op(model: dsl.Input[dsl.Model]):
            return dsl.ContainerSpec(
                image='dummy',
                args=[placeholders.InputValuePlaceholder('model')],
            )

        with self.assertRaisesRegex(
            TypeError,
            ' type "system.Model@0.0.1" cannot be paired with InputValuePlaceholder.',
        ):

            @dsl.pipeline(name='test-pipeline')
            def my_pipeline():
                downstream_op(model=upstream_op().output)

    def test_compile_pipeline_with_misused_inputpath_should_raise_error(self):

        @dsl.container_component
        def component_op(text: str):
            return dsl.ContainerSpec(
                image='dummy',
                args=[placeholders.InputPathPlaceholder('text')],
            )

        with self.assertRaisesRegex(
            TypeError,
            ' type "String" cannot be paired with InputPathPlaceholder.',
        ):

            @dsl.pipeline(name='test-pipeline')
            def my_pipeline(text: str):
                component_op(text=text)

    def test_compile_pipeline_with_missing_task_should_raise_error(self):

        with self.assertRaisesRegex(
            ValueError, 'Task is missing from pipeline.'
        ):

            @dsl.pipeline(name='test-pipeline')
            def my_pipeline(text: str):
                pass

    def test_compile_pipeline_with_misused_inputuri_should_raise_error(self):

        @dsl.container_component
        def component_op(value: float):
            return dsl.ContainerSpec(
                image='dummy',
                args=[placeholders.InputUriPlaceholder('value')],
            )

        with self.assertRaisesRegex(
            TypeError,
            ' type "Float" cannot be paired with InputUriPlaceholder.',
        ):

            @dsl.pipeline(name='test-pipeline')
            def my_pipeline(value: float):
                component_op(value=value)

    def test_compile_pipeline_with_misused_outputuri_should_raise_error(self):

        @dsl.container_component
        def component_op(value: dsl.OutputPath(int)):
            return dsl.ContainerSpec(
                image='dummy',
                args=[placeholders.OutputUriPlaceholder('value')],
            )

        with self.assertRaisesRegex(
            TypeError,
            ' type "Integer" cannot be paired with OutputUriPlaceholder.',
        ):

            @dsl.pipeline(name='test-pipeline')
            def my_pipeline():
                component_op()

    def test_compile_pipeline_with_invalid_name_should_raise_error(self):

        @dsl.pipeline(name='')
        def my_pipeline():
            VALID_PRODUCER_COMPONENT_SAMPLE(input_param='input')

        with tempfile.TemporaryDirectory() as tmpdir:
            output_path = os.path.join(tmpdir, 'output.yaml')

            compiler.Compiler().compile(
                pipeline_func=my_pipeline, package_path=output_path
            )

    def test_set_pipeline_root_through_pipeline_decorator(self):

        @dsl.pipeline(name='test-pipeline', pipeline_root='gs://path')
        def my_pipeline():
            VALID_PRODUCER_COMPONENT_SAMPLE(input_param='input')

        self.assertEqual(
            my_pipeline.pipeline_spec.default_pipeline_root, 'gs://path'
        )

    def test_set_display_name_through_pipeline_decorator(self):

        @dsl.pipeline(display_name='my display name')
        def my_pipeline():
            VALID_PRODUCER_COMPONENT_SAMPLE(input_param='input')

        self.assertEqual(
            my_pipeline.pipeline_spec.pipeline_info.display_name,
            'my display name',
        )

    def test_set_name_and_display_name_through_pipeline_decorator(self):

        @dsl.pipeline(
            name='my-pipeline-name',
            display_name='my display name',
        )
        def my_pipeline():
            VALID_PRODUCER_COMPONENT_SAMPLE(input_param='input')

        self.assertEqual(
            my_pipeline.pipeline_spec.pipeline_info.name, 'my-pipeline-name'
        )
        self.assertEqual(
            my_pipeline.pipeline_spec.pipeline_info.display_name,
            'my display name',
        )

    def test_set_description_through_pipeline_decorator(self):

        @dsl.pipeline(description='Prefer me.')
        def my_pipeline():
            """Don't prefer me"""
            VALID_PRODUCER_COMPONENT_SAMPLE(input_param='input')

        self.assertEqual(
            my_pipeline.pipeline_spec.pipeline_info.description, 'Prefer me.'
        )

    def test_set_description_through_pipeline_docstring_short(self):

        @dsl.pipeline
        def my_pipeline():
            """Docstring-specified description."""
            VALID_PRODUCER_COMPONENT_SAMPLE(input_param='input')

        self.assertEqual(
            my_pipeline.pipeline_spec.pipeline_info.description,
            'Docstring-specified description.',
        )

    def test_set_description_through_pipeline_docstring_long(self):

        @dsl.pipeline
        def my_pipeline():
            """Docstring-specified description.

            More information about this pipeline."""
            VALID_PRODUCER_COMPONENT_SAMPLE(input_param='input')

        self.assertEqual(
            my_pipeline.pipeline_spec.pipeline_info.description,
            'Docstring-specified description.\nMore information about this pipeline.',
        )

    def test_passing_string_parameter_to_artifact_should_error(self):

        @dsl.container_component
        def component_op(some_input: dsl.Input[dsl.Artifact]):
            return dsl.ContainerSpec(
                image='dummy',
                args=[some_input.path],
            )

        with self.assertRaisesRegex(
            type_utils.InconsistentTypeException,
            "Incompatible argument passed to the input 'some_input' of "
            "component 'component-op': Argument type 'STRING' is incompatible "
            "with the input type 'system.Artifact@0.0.1'",
        ):

            @dsl.pipeline(name='test-pipeline', pipeline_root='gs://path')
            def my_pipeline(input1: str):
                component_op(some_input=input1)

    def test_passing_missing_type_annotation_on_pipeline_input_should_error(
        self,
    ):

        with self.assertRaisesRegex(
            TypeError, 'Missing type annotation for argument: input1'
        ):

            @dsl.pipeline(name='test-pipeline', pipeline_root='gs://path')
            def my_pipeline(input1):
                pass

    def test_passing_generic_artifact_to_input_expecting_concrete_artifact(
        self,
    ):

        @dsl.container_component
        def producer_op1(output: dsl.Output[dsl.Artifact]):
            return dsl.ContainerSpec(
                image='dummy',
                args=[output.path],
            )

        @dsl.component
        def producer_op2(output: dsl.Output[dsl.Artifact]):
            pass

        @dsl.container_component
        def consumer_op1(input1: dsl.Input[dsl.Artifact]):
            return dsl.ContainerSpec(
                image='dummy',
                args=[input1.path],
            )

        @dsl.component
        def consumer_op2(input1: dsl.Input[dsl.Dataset]):
            pass

        @dsl.pipeline(name='test-pipeline')
        def my_pipeline():
            consumer_op1(input1=producer_op1().output)
            consumer_op1(input1=producer_op2().output)
            consumer_op2(input1=producer_op1().output)
            consumer_op2(input1=producer_op2().output)

        with tempfile.TemporaryDirectory() as tmpdir:
            target_yaml_file = os.path.join(tmpdir, 'result.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_pipeline, package_path=target_yaml_file
            )

            self.assertTrue(os.path.exists(target_yaml_file))

    def test_passing_concrete_artifact_to_input_expecting_generic_artifact(
        self,
    ):

        @dsl.container_component
        def producer_op1(output: dsl.Output[dsl.Dataset]):
            return dsl.ContainerSpec(
                image='dummy',
                args=[output.path],
            )

        @dsl.component
        def producer_op2(output: dsl.Output[dsl.Model]):
            pass

        @dsl.container_component
        def consumer_op1(input1: dsl.Input[dsl.Artifact]):
            return dsl.ContainerSpec(
                image='dummy',
                args=[input1.path],
            )

        @dsl.component
        def consumer_op2(input1: dsl.Input[dsl.Artifact]):
            pass

        @dsl.pipeline(name='test-pipeline')
        def my_pipeline():
            consumer_op1(input1=producer_op1().output)
            consumer_op1(input1=producer_op2().output)
            consumer_op2(input1=producer_op1().output)
            consumer_op2(input1=producer_op2().output)

        with tempfile.TemporaryDirectory() as tmpdir:
            target_yaml_file = os.path.join(tmpdir, 'result.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_pipeline, package_path=target_yaml_file
            )

            self.assertTrue(os.path.exists(target_yaml_file))

    def test_passing_arbitrary_artifact_to_input_expecting_concrete_artifact(
        self,
    ):

        @dsl.container_component
        def producer_op1(output: dsl.Output[dsl.Artifact]):
            return dsl.ContainerSpec(
                image='dummy',
                args=[output.path],
            )

        @dsl.component
        def consumer_op(input1: dsl.Input[dsl.Dataset]):
            pass

        @dsl.pipeline(name='test-pipeline')
        def my_pipeline():
            consumer_op(input1=producer_op1().output)

        with tempfile.TemporaryDirectory() as tmpdir:
            target_yaml_file = os.path.join(tmpdir, 'result.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_pipeline, package_path=target_yaml_file
            )

            self.assertTrue(os.path.exists(target_yaml_file))

    def test_invalid_data_dependency_loop(self):

        with self.assertRaisesRegex(
            compiler_utils.InvalidTopologyException,
            r'Illegal task dependency across DSL context managers\. A downstream task cannot depend on an upstream task within a dsl\.ParallelFor context unless the downstream is within that context too or the outputs are begin fanned-in to a list using dsl\.Collected\. Found task dummy-op which depends on upstream task producer-op within an uncommon dsl\.ParallelFor context\.',
        ):

            @dsl.pipeline(name='test-pipeline')
            def my_pipeline(val: bool):
                with dsl.ParallelFor(['a, b']):
                    producer_task = producer_op()

                dummy_op(msg=producer_task.output)

    def test_invalid_data_dependency_condition(self):

        with self.assertRaisesRegex(
            compiler_utils.InvalidTopologyException,
            r'Illegal task dependency .* within a dsl\.If context .*',
        ):

            @dsl.pipeline(name='test-pipeline')
            def my_pipeline(val: bool):
                with dsl.If(val == False):
                    producer_task = producer_op()

                dummy_op(msg=producer_task.output)

    def test_valid_data_dependency_condition(self):

        @dsl.pipeline(name='test-pipeline')
        def my_pipeline(val: bool):
            with dsl.If(val == False):
                producer_task = producer_op()
                dummy_op(msg=producer_task.output)

        with tempfile.TemporaryDirectory() as tmpdir:
            package_path = os.path.join(tmpdir, 'pipeline.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_pipeline, package_path=package_path
            )

    def test_invalid_data_dependency_exit_handler(self):

        with self.assertRaisesRegex(
            compiler_utils.InvalidTopologyException,
            r'Illegal task dependency across DSL context managers\. A downstream task cannot depend on an upstream task within a dsl\.ExitHandler context unless the downstream is within that context too\. Found task dummy-op which depends on upstream task producer-op-2 within an uncommon dsl\.ExitHandler context\.',
        ):

            @dsl.pipeline(name='test-pipeline')
            def my_pipeline(val: bool):
                first_producer = producer_op()
                with dsl.ExitHandler(first_producer):
                    producer_task = producer_op()

                dummy_op(msg=producer_task.output)

    def test_valid_data_dependency_exit_handler(self):

        @dsl.pipeline(name='test-pipeline')
        def my_pipeline(val: bool):
            first_producer = producer_op()
            with dsl.ExitHandler(first_producer):
                producer_task = producer_op()
                dummy_op(msg=producer_task.output)

        with tempfile.TemporaryDirectory() as tmpdir:
            package_path = os.path.join(tmpdir, 'pipeline.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_pipeline, package_path=package_path
            )

    def test_use_task_final_status_in_non_exit_op(self):

        @dsl.component
        def print_op(status: PipelineTaskFinalStatus):
            return status

        with self.assertRaisesRegex(
            ValueError,
            'PipelineTaskFinalStatus can only be used in an exit task.',
        ):

            @dsl.pipeline(name='test-pipeline')
            def my_pipeline(text: bool):
                print_op()

    def test_use_task_final_status_in_non_exit_op_yaml(self):

        @dsl.container_component
        def print_op(message: dsl.PipelineTaskFinalStatus):
            return dsl.ContainerSpec(
                image='python:3.11',
                command=['echo', message],
            )

        with tempfile.TemporaryDirectory() as directory:
            path = os.path.join(directory, 'component.yaml')
            compiler.Compiler().compile(print_op, path)
            print_op = components.load_component_from_file(path)

        with self.assertRaisesRegex(
            ValueError,
            'PipelineTaskFinalStatus can only be used in an exit task.',
        ):

            @dsl.pipeline(name='test-pipeline')
            def my_pipeline(text: bool):
                print_op()

    def test_task_final_status_parameter_type_is_used(self):
        # previously compiled to STRUCT type, so checking that this is updated

        @dsl.component
        def exit_comp(status: dsl.PipelineTaskFinalStatus):
            print(status)

        @dsl.pipeline
        def my_pipeline():
            exit_task = exit_comp()
            with dsl.ExitHandler(exit_task=exit_task):
                print_and_return(text='hi')

        self.assertEqual(
            my_pipeline.pipeline_spec.components['comp-exit-comp']
            .input_definitions.parameters['status']
            .parameter_type,
            pipeline_spec_pb2.ParameterType.TASK_FINAL_STATUS,
        )

    def test_compile_parallel_for_with_valid_parallelism(self):

        @dsl.component
        def producer_op(item: str) -> str:
            return item

        @dsl.pipeline(name='test-parallel-for-with-parallelism')
        def my_pipeline(text: bool):
            with dsl.ParallelFor(items=['a', 'b'], parallelism=2) as item:
                producer_task = producer_op(item=item)

        with tempfile.TemporaryDirectory() as tempdir:
            output_yaml = os.path.join(tempdir, 'result.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_pipeline, package_path=output_yaml
            )
            with open(output_yaml, 'r') as f:
                pipeline_spec = yaml.safe_load(f)
        self.assertEqual(
            pipeline_spec['root']['dag']['tasks']['for-loop-2'][
                'iteratorPolicy'
            ]['parallelismLimit'],
            2,
        )

    def test_compile_parallel_for_with_incompatible_input_type(self):

        @dsl.component
        def producer_op(item: str) -> str:
            return item

        @dsl.component
        def list_dict_maker() -> List[Dict[str, int]]:
            return [{'a': 1, 'b': 2}, {'a': 2, 'b': 3}, {'a': 3, 'b': 4}]

        with self.assertRaisesRegex(
            type_utils.InconsistentTypeException,
            "Incompatible argument passed to the input 'item' of component 'producer-op': Argument type 'NUMBER_INTEGER' is incompatible with the input type 'STRING'",
        ):

            @dsl.pipeline
            def my_pipeline(text: bool):
                with dsl.ParallelFor(items=list_dict_maker().output) as item:
                    producer_task = producer_op(item=item.a)

    def test_compile_parallel_for_with_relaxed_type_checking(self):

        @dsl.component
        def producer_op(item: str) -> str:
            return item

        @dsl.component
        def list_dict_maker() -> List[Dict]:
            return [{'a': 1, 'b': 2}, {'a': 2, 'b': 3}, {'a': 3, 'b': 4}]

        @dsl.pipeline
        def my_pipeline(text: bool):
            with dsl.ParallelFor(items=list_dict_maker().output) as item:
                producer_task = producer_op(item=item.a)

    def test_compile_parallel_for_with_invalid_parallelism(self):

        @dsl.component
        def producer_op(item: str) -> str:
            return item

        with self.assertRaisesRegex(
            ValueError, 'ParallelFor parallelism must be >= 0.'
        ):

            @dsl.pipeline(name='test-parallel-for-with-parallelism')
            def my_pipeline(text: bool):
                with dsl.ParallelFor(items=['a', 'b'], parallelism=-2) as item:
                    producer_task = producer_op(item=item)

    def test_compile_parallel_for_with_zero_parallelism(self):

        @dsl.component
        def producer_op(item: str) -> str:
            return item

        @dsl.pipeline(name='test-parallel-for-with-parallelism')
        def my_pipeline(text: bool):
            with dsl.ParallelFor(items=['a', 'b'], parallelism=0) as item:
                producer_task = producer_op(item=item)

            with dsl.ParallelFor(items=['a', 'b']) as item:
                producer_task = producer_op(item=item)

        with tempfile.TemporaryDirectory() as tempdir:
            output_yaml = os.path.join(tempdir, 'result.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_pipeline, package_path=output_yaml
            )
            with open(output_yaml, 'r') as f:
                pipeline_spec = yaml.safe_load(f)
        for_loop_2 = pipeline_spec['root']['dag']['tasks']['for-loop-2']
        for_loop_4 = pipeline_spec['root']['dag']['tasks']['for-loop-4']
        with self.assertRaises(KeyError):
            for_loop_2['iteratorPolicy']
        with self.assertRaises(KeyError):
            for_loop_4['iteratorPolicy']

    def test_cannot_compile_parallel_for_with_single_param(self):

        with self.assertRaisesRegex(
            ValueError,
            r'Cannot iterate over a single parameter using `dsl\.ParallelFor`\. Expected a list of parameters as argument to `items`\.',
        ):

            @dsl.pipeline
            def my_pipeline():
                single_param_task = print_and_return(text='string')
                with dsl.ParallelFor(items=single_param_task.output) as item:
                    print_and_return(text=item)

    def test_compile_parallel_for_with_param_and_depending_task(self):

        @dsl.component
        def print_op(s: str):
            print(s)

        @dsl.pipeline
        def my_pipeline(param: str):
            with dsl.ParallelFor(items=['a', 'b']) as item:
                parallel_tasks = print_op(s=item)
            print_op(s=param).after(parallel_tasks)

        with tempfile.TemporaryDirectory() as tempdir:
            output_yaml = os.path.join(tempdir, 'result.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_pipeline, package_path=output_yaml
            )

    def test_cannot_compile_parallel_for_with_single_artifact(self):

        with self.assertRaisesRegex(
            ValueError,
            r'Cannot iterate over a single artifact using `dsl\.ParallelFor`\. Expected a list of artifacts as argument to `items`\.',
        ):

            @dsl.pipeline
            def my_pipeline():
                single_artifact_task = print_and_return_as_artifact(
                    text='string'
                )
                with dsl.ParallelFor(items=single_artifact_task.output) as item:
                    print_artifact(a=item)

    def test_pipeline_in_pipeline(self):

        @dsl.pipeline(name='graph-component')
        def graph_component(msg: str):
            print_op(message=msg)

        @dsl.pipeline(name='test-pipeline')
        def my_pipeline():
            graph_component(msg='hello')

        with tempfile.TemporaryDirectory() as tmpdir:
            output_yaml = os.path.join(tmpdir, 'result.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_pipeline, package_path=output_yaml
            )
            self.assertTrue(os.path.exists(output_yaml))

            with open(output_yaml, 'r') as f:
                pipeline_spec = yaml.safe_load(f)
                self.assertEqual(2, len(pipeline_spec['components']))
                self.assertTrue('comp-print-op' in pipeline_spec['components'])
                self.assertTrue(
                    'comp-graph-component' in pipeline_spec['components']
                )
                self.assertEqual(
                    1, len(pipeline_spec['deploymentSpec']['executors'])
                )
                self.assertTrue(
                    'exec-print-op'
                    in pipeline_spec['deploymentSpec']['executors']
                )

    def test_pipeline_in_pipeline_with_conditions_in_both(self):
        # The inner and outer pipelines both create groups named
        # condition-branches-1, condition-2 and condition-3.

        @dsl.pipeline(name='inner-pipeline')
        def inner_pipeline(flag: str):
            with dsl.If(flag == 'a'):
                print_op(message='inner if')
            with dsl.Else():
                print_op(message='inner else')

        @dsl.pipeline(name='outer-pipeline')
        def outer_pipeline(flag: str = 'a'):
            with dsl.If(flag == 'a'):
                print_op(message='outer if')
            with dsl.Else():
                print_op(message='outer else')
            inner_pipeline(flag=flag)

        with tempfile.TemporaryDirectory() as temporary_directory:
            output_yaml = os.path.join(temporary_directory, 'result.yaml')
            compiler.Compiler().compile(
                pipeline_func=outer_pipeline, package_path=output_yaml
            )
            with open(output_yaml, 'r') as output_file:
                pipeline_spec = yaml.safe_load(output_file)

        components = pipeline_spec['components']
        for name, component in components.items():
            self.assertTrue(
                'dag' in component or 'executorLabel' in component,
                f'{name} has no implementation',
            )

        def component_for(task: Dict[str, Any]) -> Dict[str, Any]:
            return components[task['componentRef']['name']]

        def branch_messages(dag: Dict[str, Any]) -> List[List[str]]:
            """Returns the print_op messages of each branch, in branch order."""
            [branches_task] = [
                task
                for task in dag['tasks'].values()
                if task['componentRef']['name'].startswith(
                    'comp-condition-branches'
                )
            ]
            branch_tasks = component_for(branches_task)['dag']['tasks']
            messages = []
            for branch_name in sorted(branch_tasks):
                branch_dag = component_for(branch_tasks[branch_name])['dag']
                messages.append(
                    [
                        task['inputs']['parameters']['message']['runtimeValue'][
                            'constant'
                        ]
                        for task in branch_dag['tasks'].values()
                    ]
                )
            return messages

        self.assertEqual(
            [['outer if'], ['outer else']],
            branch_messages(pipeline_spec['root']['dag']),
        )
        inner_component_name = pipeline_spec['root']['dag']['tasks'][
            'inner-pipeline'
        ]['componentRef']['name']
        self.assertEqual(
            [['inner if'], ['inner else']],
            branch_messages(components[inner_component_name]['dag']),
        )

    def test_pipeline_with_invalid_output(self):
        with self.assertRaisesRegex(
            ValueError, r'Pipeline or component output not defined: msg1'
        ):

            @dsl.pipeline
            def my_pipeline() -> NamedTuple(
                'Outputs',
                [
                    ('msg', str),
                ],
            ):
                task = print_and_return(text='Hello')
                output = collections.namedtuple('Outputs', ['msg1'])
                return output(task.output)

    def test_pipeline_with_missing_output(self):
        with self.assertRaisesRegex(ValueError, 'Missing pipeline output: msg'):

            @dsl.pipeline
            def my_pipeline() -> NamedTuple(
                'Outputs',
                [
                    ('msg', str),
                ],
            ):
                task = print_and_return(text='Hello')

        with self.assertRaisesRegex(
            ValueError, 'Missing pipeline output: model'
        ):

            @dsl.pipeline
            def my_pipeline() -> NamedTuple(
                'Outputs',
                [
                    ('model', dsl.Model),
                ],
            ):
                task = print_and_return(text='Hello')

    def test_pipeline_reusing_other_pipeline_multiple_times(self):

        @dsl.pipeline()
        def reusable_pipeline():
            print_op(message='Reused pipeline')

        @dsl.pipeline()
        def do_something_else_pipeline():
            print_op(message='Do something else pipeline')

            reusable_pipeline()

        @dsl.pipeline()
        def orchestrator_pipeline():
            reusable_pipeline()

            do_something_else_pipeline()

        with tempfile.TemporaryDirectory() as tmpdir:
            output_yaml = os.path.join(tmpdir, 'result.yaml')
            compiler.Compiler().compile(
                pipeline_func=orchestrator_pipeline, package_path=output_yaml
            )
            self.assertTrue(os.path.exists(output_yaml))

            with open(output_yaml, 'r') as f:
                pipeline_spec = yaml.safe_load(f)
                tasks = [
                    comp.get('dag', {}).get('tasks', {})
                    for comp in pipeline_spec['components'].values()
                ]
                component_refs = [
                    [
                        x.get('componentRef', {}).get('name')
                        for x in task.values()
                    ]
                    for task in tasks
                ]
                all_component_refs = [
                    item for sublist in component_refs for item in sublist
                ]
                counted_refs = collections.Counter(all_component_refs)
                print(counted_refs)
                self.assertEqual(1, max(counted_refs.values()))

    def test_pipeline_with_parameterized_container_image(self):
        with tempfile.TemporaryDirectory() as tmpdir:

            @dsl.component(base_image='docker.io/python:3.11.17')
            def empty_component():
                pass

            @dsl.pipeline()
            def simple_pipeline(img: str):
                task = empty_component()
                # overwrite base_image="docker.io/python:3.11.17"
                task.set_container_image(img)

            output_yaml = os.path.join(tmpdir, 'result.yaml')
            compiler.Compiler().compile(
                pipeline_func=simple_pipeline,
                package_path=output_yaml,
                pipeline_parameters={'img': 'someimage'},
            )
            self.assertTrue(os.path.exists(output_yaml))

            with open(output_yaml, 'r') as f:
                pipeline_spec = yaml.safe_load(f)
                container = pipeline_spec['deploymentSpec']['executors'][
                    'exec-empty-component'
                ]['container']
                self.assertEqual(
                    container['image'],
                    "{{$.inputs.parameters['pipelinechannel--img']}}",
                )
                # A parameter value should result in 2 input parameters
                # One for storing pipeline channel template to be resolved during runtime.
                # Two for holding the key to the resolved input.
                input_parameters = pipeline_spec['root']['dag']['tasks'][
                    'empty-component'
                ]['inputs']['parameters']
                self.assertTrue('base_image' in input_parameters)
                self.assertTrue('pipelinechannel--img' in input_parameters)

    def test_pipeline_with_parameterized_container_image_inside_parallel_for(
        self,
    ):
        with tempfile.TemporaryDirectory() as tmpdir:

            @dsl.component(base_image='docker.io/python:3.11.17')
            def empty_component(idx: int):
                del idx

            @dsl.pipeline()
            def simple_pipeline(img: str):
                with dsl.ParallelFor(items=[1, 2]) as item:
                    task = empty_component(idx=item)
                    task.set_container_image(img)

            output_yaml = os.path.join(tmpdir, 'result.yaml')
            compiler.Compiler().compile(
                pipeline_func=simple_pipeline,
                package_path=output_yaml,
                pipeline_parameters={'img': 'someimage'},
            )

            self.assertTrue(os.path.exists(output_yaml))

            with open(output_yaml, 'r') as f:
                pipeline_spec = yaml.safe_load(f)

            loop_components = {
                name: comp
                for name, comp in pipeline_spec['components'].items()
                if name.startswith('comp-for-loop')
            }
            self.assertTrue(
                loop_components,
                'Expected to find at least one ParallelFor component in the pipeline spec',
            )

            loop_component = next(iter(loop_components.values()))
            input_parameters = loop_component['inputDefinitions']['parameters']
            self.assertIn('pipelinechannel--img', input_parameters)

            loop_tasks = loop_component['dag']['tasks']
            self.assertIn('empty-component', loop_tasks)
            loop_task_inputs = loop_tasks['empty-component']['inputs'][
                'parameters'
            ]
            self.assertIn('base_image', loop_task_inputs)
            self.assertIn('pipelinechannel--img', loop_task_inputs)

    def test_pipeline_with_constant_container_image(self):
        with tempfile.TemporaryDirectory() as tmpdir:

            @dsl.component(base_image='docker.io/python:3.11.17')
            def empty_component():
                pass

            @dsl.pipeline()
            def simple_pipeline():
                task = empty_component()
                # overwrite base_image="docker.io/python:3.11.17"
                task.set_container_image('constant-value')

            output_yaml = os.path.join(tmpdir, 'result.yaml')
            compiler.Compiler().compile(
                pipeline_func=simple_pipeline, package_path=output_yaml
            )

            self.assertTrue(os.path.exists(output_yaml))

            with open(output_yaml, 'r') as f:
                pipeline_spec = yaml.safe_load(f)
                container = pipeline_spec['deploymentSpec']['executors'][
                    'exec-empty-component'
                ]['container']
                self.assertEqual(container['image'], 'constant-value')
                # A constant value should yield no parameters
                dag_task = pipeline_spec['root']['dag']['tasks'][
                    'empty-component'
                ]
                self.assertTrue('inputs' not in dag_task)

    def test_compile_with_kubernetes_manifest_format(self):
        with tempfile.TemporaryDirectory() as tmpdir:

            @dsl.pipeline(
                name='my-pipeline', description='A simple test pipeline'
            )
            def my_pipeline(input1: str):
                print_op(message=input1)

            pipeline_name = 'test-pipeline'
            pipeline_display_name = 'Test Pipeline'
            pipeline_version_name = 'test-pipeline-v1'
            pipeline_version_display_name = 'Test Pipeline Version'
            namespace = 'test-ns'

            package_path = os.path.join(tmpdir, 'pipeline.yaml')

            # Test with include_pipeline_manifest=True
            kubernetes_manifest_options = KubernetesManifestOptions(
                pipeline_name=pipeline_name,
                pipeline_display_name=pipeline_display_name,
                pipeline_version_name=pipeline_version_name,
                pipeline_version_display_name=pipeline_version_display_name,
                namespace=namespace,
                include_pipeline_manifest=True,
            )

            compiler.Compiler().compile(
                pipeline_func=my_pipeline,
                package_path=package_path,
                kubernetes_manifest_options=kubernetes_manifest_options,
                kubernetes_manifest_format=True,
            )

            with open(package_path, 'r') as f:
                documents = list(yaml.safe_load_all(f))

            # Should have both Pipeline and PipelineVersion manifests
            self.assertEqual(len(documents), 2)

            # Check Pipeline manifest
            pipeline_manifest = documents[0]
            self.assertEqual(pipeline_manifest['kind'], 'Pipeline')
            self.assertEqual(
                pipeline_manifest['metadata']['name'], pipeline_name
            )
            self.assertEqual(
                pipeline_manifest['spec']['displayName'], pipeline_display_name
            )
            self.assertEqual(
                pipeline_manifest['spec']['description'],
                'A simple test pipeline',
            )
            self.assertEqual(
                pipeline_manifest['metadata']['namespace'], namespace
            )

            # Check PipelineVersion manifest
            pipeline_version_manifest = documents[1]
            self.assertEqual(
                pipeline_version_manifest['kind'], 'PipelineVersion'
            )
            self.assertEqual(
                pipeline_version_manifest['metadata']['name'],
                pipeline_version_name,
            )
            self.assertEqual(
                pipeline_version_manifest['spec']['displayName'],
                pipeline_version_display_name,
            )
            self.assertEqual(
                pipeline_version_manifest['spec']['description'],
                'A simple test pipeline',
            )
            self.assertEqual(
                pipeline_version_manifest['spec']['pipelineName'], pipeline_name
            )
            self.assertEqual(
                pipeline_version_manifest['metadata']['namespace'], namespace
            )
            self.assertNotIn('platformSpec', pipeline_version_manifest['spec'])

            # Test with include_pipeline_manifest=False and has a platform spec
            @dsl.pipeline(
                name='my-pipeline',
                description='A simple test pipeline with platform spec',
                pipeline_config=dsl.PipelineConfig(
                    workspace=dsl.WorkspaceConfig(size='25Gi'),
                ),
            )
            def my_pipeline(input1: str):
                print_op(message=input1)

            package_path2 = os.path.join(tmpdir, 'pipeline2.yaml')
            kubernetes_manifest_options2 = KubernetesManifestOptions(
                pipeline_name=pipeline_name,
                pipeline_display_name=pipeline_display_name,
                pipeline_version_name=pipeline_version_name,
                pipeline_version_display_name=pipeline_version_display_name,
                namespace=namespace,
                include_pipeline_manifest=False,
            )

            compiler.Compiler().compile(
                pipeline_func=my_pipeline,
                package_path=package_path2,
                kubernetes_manifest_options=kubernetes_manifest_options2,
                kubernetes_manifest_format=True,
            )

            with open(package_path2, 'r') as f:
                documents2 = list(yaml.safe_load_all(f))

            # Should have only PipelineVersion manifest
            self.assertEqual(len(documents2), 1)

            # Check PipelineVersion manifest
            pipeline_version_manifest2 = documents2[0]
            self.assertEqual(
                pipeline_version_manifest2['kind'], 'PipelineVersion'
            )
            self.assertEqual(
                pipeline_version_manifest2['metadata']['name'],
                pipeline_version_name,
            )
            self.assertEqual(
                pipeline_version_manifest2['spec']['displayName'],
                pipeline_version_display_name,
            )
            self.assertEqual(
                pipeline_version_manifest2['spec']['pipelineName'],
                pipeline_name,
            )
            self.assertEqual(
                pipeline_version_manifest2['metadata']['namespace'], namespace
            )
            self.assertEqual(
                pipeline_version_manifest2['spec']['platformSpec'],
                {
                    'platforms': {
                        'kubernetes': {
                            'pipelineConfig': {
                                'workspace': {
                                    'kubernetes': {'pvcSpecPatch': {}},
                                    'size': '25Gi',
                                }
                            }
                        }
                    }
                },
            )


class TestParallelForDictItemScoping(parameterized.TestCase):
    """Fields of dict loop items used below other groups (#13273)."""

    ITEMS = [
        {'who': 'alice', 'greeting': 'hello alice'},
        {'who': 'bob', 'greeting': 'hello bob'},
    ]

    @staticmethod
    def _spec(pipeline_func) -> Dict[str, Any]:
        return json_format.MessageToDict(pipeline_func.pipeline_spec)

    @staticmethod
    def _input_names(component: Dict[str, Any]) -> List[str]:
        return sorted(
            component.get('inputDefinitions', {}).get('parameters', {})
        )

    @staticmethod
    def _named(entries: Dict[str, Any], prefix: str) -> List[Any]:
        # Group ids come from a shared counter, so match by kind only.
        return [
            value
            for name, value in sorted(entries.items())
            if re.fullmatch(rf'{prefix}-\d+', name)
        ]

    def _only(self, entries: Dict[str, Any], prefix: str) -> Any:
        matches = self._named(entries, prefix)
        self.assertLen(matches, 1, f'expected one {prefix} in {list(entries)}')
        return matches[0]

    def _loop_item_input(self, spec: Dict[str, Any]) -> str:
        loop = self._only(spec['components'], 'comp-for-loop')
        (name,) = [
            n
            for n in self._input_names(loop)
            if re.fullmatch(r'pipelinechannel--loop-item-param-\d+', n)
        ]
        return name

    def test_field_used_inside_condition_in_loop(self):
        @dsl.component
        def show(msg: str) -> str:
            return msg

        @dsl.pipeline
        def my_pipeline(should_run: bool = True):
            with dsl.ParallelFor(items=self.ITEMS) as item:
                with dsl.If(should_run == True):  # noqa: E712
                    show(msg=item.greeting)

        spec = self._spec(my_pipeline)
        item_input = self._loop_item_input(spec)
        condition = self._only(spec['components'], 'comp-condition')
        self.assertIn(item_input, self._input_names(condition))
        msg = condition['dag']['tasks']['show']['inputs']['parameters']['msg']
        self.assertEqual(
            msg,
            {
                'componentInputParameter': item_input,
                'parameterExpressionSelector': 'parseJson(string_value)["greeting"]',
            },
        )
        # The loop passes its whole item to the condition.
        loop_dag = self._only(spec['components'], 'comp-for-loop')['dag']
        condition_task = self._only(loop_dag['tasks'], 'condition')
        self.assertEqual(
            condition_task['inputs']['parameters'][item_input],
            {'componentInputParameter': item_input},
        )

    def test_field_used_inside_nested_conditions_in_loop(self):
        @dsl.component
        def show(msg: str) -> str:
            return msg

        @dsl.pipeline
        def my_pipeline(a: bool = True, b: bool = True):
            with dsl.ParallelFor(items=self.ITEMS) as item:
                with dsl.If(a == True):  # noqa: E712
                    with dsl.If(b == True):  # noqa: E712
                        show(msg=item.greeting)

        spec = self._spec(my_pipeline)
        item_input = self._loop_item_input(spec)
        conditions = self._named(spec['components'], 'comp-condition')
        self.assertLen(conditions, 2)
        for component in conditions:
            self.assertIn(item_input, self._input_names(component))
        (outer,) = [c for c in conditions if 'show' not in c['dag']['tasks']]
        inner_task = self._only(outer['dag']['tasks'], 'condition')
        self.assertEqual(
            inner_task['inputs']['parameters'][item_input],
            {'componentInputParameter': item_input},
        )

    def test_condition_on_field_in_loop(self):
        @dsl.component
        def show(msg: str) -> str:
            return msg

        @dsl.pipeline
        def my_pipeline():
            with dsl.ParallelFor(items=self.ITEMS) as item:
                with dsl.If(item.who == 'alice'):
                    show(msg=item.greeting)

        spec = self._spec(my_pipeline)
        item_input = self._loop_item_input(spec)
        loop_dag = self._only(spec['components'], 'comp-for-loop')['dag']
        condition_task = self._only(loop_dag['tasks'], 'condition')
        self.assertEqual(
            condition_task['inputs']['parameters'][f'{item_input}-subvar-who'],
            {
                'componentInputParameter': item_input,
                'parameterExpressionSelector': 'parseJson(string_value)["who"]',
            },
        )
        self.assertIn(
            f"inputs.parameter_values['{item_input}-subvar-who']",
            condition_task['triggerPolicy']['condition'],
        )
        condition = self._only(spec['components'], 'comp-condition')
        msg = condition['dag']['tasks']['show']['inputs']['parameters']['msg']
        self.assertEqual(msg['componentInputParameter'], item_input)

    def test_field_does_not_leak_above_its_loop(self):
        @dsl.component
        def show(msg: str) -> str:
            return msg

        @dsl.component
        def on_exit():
            pass

        @dsl.pipeline
        def my_pipeline():
            exit_task = on_exit()
            with dsl.ExitHandler(exit_task):
                with dsl.ParallelFor(items=self.ITEMS) as item:
                    show(msg=item.greeting)

        spec = self._spec(my_pipeline)
        exit_handler = self._only(spec['components'], 'comp-exit-handler')
        self.assertEqual(self._input_names(exit_handler), [])
        exit_handler_task = self._only(
            spec['root']['dag']['tasks'], 'exit-handler'
        )
        self.assertNotIn('inputs', exit_handler_task)

    def test_outer_loop_field_used_in_inner_loop(self):
        @dsl.component
        def show(msg: str, n: int) -> str:
            return f'{msg} {n}'

        @dsl.pipeline
        def my_pipeline():
            with dsl.ParallelFor(items=self.ITEMS) as item:
                with dsl.ParallelFor(items=[1, 2]) as number:
                    show(msg=item.greeting, n=number)

        spec = self._spec(my_pipeline)
        loops = self._named(spec['components'], 'comp-for-loop')
        self.assertLen(loops, 2)
        (outer,) = [c for c in loops if 'show' not in c['dag']['tasks']]
        (inner,) = [c for c in loops if 'show' in c['dag']['tasks']]
        (outer_item,) = [
            n
            for n in self._input_names(outer)
            if re.fullmatch(r'pipelinechannel--loop-item-param-\d+', n)
        ]
        self.assertIn(outer_item, self._input_names(inner))
        msg = inner['dag']['tasks']['show']['inputs']['parameters']['msg']
        self.assertEqual(
            msg,
            {
                'componentInputParameter': outer_item,
                'parameterExpressionSelector': 'parseJson(string_value)["greeting"]',
            },
        )

    def test_inner_loop_over_field_of_input_loop_used_inside_condition(self):
        @dsl.component
        def show(msg: str) -> str:
            return msg

        @dsl.pipeline
        def my_pipeline(
            items: List[dict] = [{'who': 'alice', 'words': ['hi', 'hello']}],
        ):
            with dsl.ParallelFor(items) as item:
                with dsl.ParallelFor(item.words) as word:
                    with dsl.If(item.who == 'alice'):
                        show(msg=word)

        spec = self._spec(my_pipeline)
        word_input = 'pipelinechannel--items-loop-item-subvar-words-loop-item'
        condition = self._only(spec['components'], 'comp-condition')
        self.assertIn(word_input, self._input_names(condition))
        msg = condition['dag']['tasks']['show']['inputs']['parameters']['msg']
        self.assertEqual(msg, {'componentInputParameter': word_input})
        # The inner loop passes its own item to the condition.
        (inner,) = [
            c
            for c in self._named(spec['components'], 'comp-for-loop')
            if 'condition' in str(list(c['dag']['tasks']))
        ]
        condition_task = self._only(inner['dag']['tasks'], 'condition')
        self.assertEqual(
            condition_task['inputs']['parameters'][word_input],
            {'componentInputParameter': word_input},
        )

    def test_inner_loop_over_field_of_task_output_loop_used_inside_condition(
        self,
    ):
        @dsl.component
        def make() -> List[dict]:
            return [{'who': 'alice', 'words': ['hi']}]

        @dsl.component
        def show(msg: str) -> str:
            return msg

        @dsl.pipeline
        def my_pipeline():
            items = make()
            with dsl.ParallelFor(items.output) as item:
                with dsl.ParallelFor(item.words) as word:
                    with dsl.If(item.who == 'alice'):
                        show(msg=word)

        spec = self._spec(my_pipeline)
        word_input = (
            'pipelinechannel--make-Output-loop-item-subvar-words-loop-item'
        )
        condition = self._only(spec['components'], 'comp-condition')
        self.assertIn(word_input, self._input_names(condition))
        msg = condition['dag']['tasks']['show']['inputs']['parameters']['msg']
        self.assertEqual(msg, {'componentInputParameter': word_input})

    def test_outer_item_reaches_condition_below_two_field_loops(self):
        @dsl.component
        def show(msg: str) -> str:
            return msg

        @dsl.pipeline
        def my_pipeline(
            items: List[dict] = [
                {'who': 'alice', 'groups': [{'words': ['hi']}]}
            ],
        ):
            with dsl.ParallelFor(items) as item:
                with dsl.ParallelFor(item.groups) as group:
                    with dsl.ParallelFor(group.words) as word:
                        with dsl.If(item.who == 'alice'):
                            show(msg=word)

        spec = self._spec(my_pipeline)
        item_input = 'pipelinechannel--items-loop-item'
        # Every loop below the outer one passes the outer item down, so the
        # condition on item.who can select from it.
        loops = self._named(spec['components'], 'comp-for-loop')
        self.assertLen(loops, 3)
        for loop in loops[1:]:
            self.assertIn(item_input, self._input_names(loop))
        (innermost,) = [
            c for c in loops if 'condition' in str(list(c['dag']['tasks']))
        ]
        condition_task = self._only(innermost['dag']['tasks'], 'condition')
        self.assertEqual(
            condition_task['inputs']['parameters'][f'{item_input}-subvar-who'],
            {
                'componentInputParameter': item_input,
                'parameterExpressionSelector': 'parseJson(string_value)["who"]',
            },
        )

    def test_three_level_field_loops_innermost_item_in_condition(self):
        @dsl.component
        def show(msg: str) -> str:
            return msg

        @dsl.pipeline
        def my_pipeline(
            items: List[dict] = [
                {'who': 'alice', 'groups': [{'words': ['hi']}]}
            ],
        ):
            with dsl.ParallelFor(items) as item:
                with dsl.ParallelFor(item.groups) as group:
                    with dsl.ParallelFor(group.words) as word:
                        with dsl.If(word == 'hi'):
                            show(msg=word)

        spec = self._spec(my_pipeline)
        word_input = (
            'pipelinechannel--items-loop-item-subvar-groups-loop-item'
            '-subvar-words-loop-item'
        )
        condition = self._only(spec['components'], 'comp-condition')
        self.assertEqual(self._input_names(condition), [word_input])
        msg = condition['dag']['tasks']['show']['inputs']['parameters']['msg']
        self.assertEqual(msg, {'componentInputParameter': word_input})
        # The innermost loop passes its own item to the condition.
        (innermost,) = [
            c
            for c in self._named(spec['components'], 'comp-for-loop')
            if 'condition' in str(list(c['dag']['tasks']))
        ]
        condition_task = self._only(innermost['dag']['tasks'], 'condition')
        self.assertEqual(
            condition_task['inputs']['parameters'][word_input],
            {'componentInputParameter': word_input},
        )

    def test_input_named_inside_loop_item_name_reaches_condition(self):
        @dsl.component
        def show(msg: str) -> str:
            return msg

        @dsl.pipeline
        def my_pipeline(a: str = 'x', data: List[str] = ['q']):
            with dsl.ParallelFor(data) as d:
                with dsl.If(d == 'q'):
                    show(msg=a)

        spec = self._spec(my_pipeline)
        condition = self._only(spec['components'], 'comp-condition')
        # "a" is a substring of the loop item's name but is not derived from it.
        self.assertIn('pipelinechannel--a', self._input_names(condition))
        msg = condition['dag']['tasks']['show']['inputs']['parameters']['msg']
        self.assertEqual(msg, {'componentInputParameter': 'pipelinechannel--a'})

    def test_iterated_task_output_used_inside_condition(self):
        @dsl.component
        def make() -> List[str]:
            return ['a']

        @dsl.component
        def show_list(xs: List[str]) -> str:
            return 'x'

        @dsl.pipeline
        def my_pipeline():
            items = make()
            with dsl.ParallelFor(items.output) as item:
                with dsl.If(item == 'a'):
                    show_list(xs=items.output)

        spec = self._spec(my_pipeline)
        condition = self._only(spec['components'], 'comp-condition')
        self.assertIn(
            'pipelinechannel--make-Output', self._input_names(condition)
        )
        xs = condition['dag']['tasks']['show-list']['inputs']['parameters'][
            'xs'
        ]
        self.assertEqual(
            xs, {'componentInputParameter': 'pipelinechannel--make-Output'}
        )

    def test_nested_loop_over_same_input_below_condition(self):
        @dsl.component
        def show(msg: str) -> str:
            return msg

        @dsl.pipeline
        def my_pipeline(items: List[str] = ['a']):
            with dsl.ParallelFor(items) as outer:
                with dsl.If(outer == 'a'):
                    with dsl.ParallelFor(items) as inner:
                        show(msg=inner)

        spec = self._spec(my_pipeline)
        condition = self._only(spec['components'], 'comp-condition')
        # The inner loop iterates over the pipeline input, so the condition
        # has to pass it down.
        self.assertIn('pipelinechannel--items', self._input_names(condition))


class TestCompilePipelineCaching(unittest.TestCase):
    def test_compile_pipeline_with_caching_enabled(self):
        """Test pipeline compilation with caching enabled."""

        @dsl.component
        def my_component():
            pass

        @dsl.pipeline(name='tiny-pipeline')
        def my_pipeline():
            my_task = my_component()
            my_task.set_caching_options(True)

        with tempfile.TemporaryDirectory() as tempdir:
            output_yaml = os.path.join(tempdir, 'pipeline.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_pipeline, package_path=output_yaml
            )

            with open(output_yaml, 'r') as f:
                pipeline_spec = yaml.safe_load(f)

            task_spec = pipeline_spec['root']['dag']['tasks']['my-component']
            caching_options = task_spec['cachingOptions']

            self.assertTrue(caching_options['enableCache'])

    def test_compile_pipeline_with_cache_key(self):
        """Test pipeline compilation with cache key."""

        @dsl.component
        def my_component():
            pass

        @dsl.pipeline(name='tiny-pipeline')
        def my_pipeline():
            my_task = my_component()
            my_task.set_caching_options(True, cache_key='MY_KEY')

        with tempfile.TemporaryDirectory() as tempdir:
            output_yaml = os.path.join(tempdir, 'pipeline.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_pipeline, package_path=output_yaml
            )

            with open(output_yaml, 'r') as f:
                pipeline_spec = yaml.safe_load(f)

            task_spec = pipeline_spec['root']['dag']['tasks']['my-component']
            caching_options = task_spec['cachingOptions']

            self.assertTrue(caching_options['enableCache'])
            self.assertEqual(caching_options['cacheKey'], 'MY_KEY')

    def test_compile_pipeline_with_caching_disabled(self):
        """Test pipeline compilation with caching disabled."""

        @dsl.component
        def my_component():
            pass

        @dsl.pipeline(name='tiny-pipeline')
        def my_pipeline():
            my_task = my_component()
            my_task.set_caching_options(False)

        with tempfile.TemporaryDirectory() as tempdir:
            output_yaml = os.path.join(tempdir, 'pipeline.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_pipeline, package_path=output_yaml
            )

            with open(output_yaml, 'r') as f:
                pipeline_spec = yaml.safe_load(f)

            task_spec = pipeline_spec['root']['dag']['tasks']['my-component']
            caching_options = task_spec.get('cachingOptions', {})

            self.assertEqual(caching_options, {})


class V2NamespaceAliasTest(unittest.TestCase):
    """Test that imports of both modules and objects are aliased (e.g. all
    import path variants work)."""

    # Note: The DeprecationWarning is only raised on the first import where
    # the kfp.v2 module is loaded. Due to the way we run tests in CI/CD, we cannot ensure that the kfp.v2 module will first be loaded in these tests,
    # so we do not test for the DeprecationWarning here.

    def test_import_namespace(self):
        from kfp import v2

        @v2.dsl.component
        def hello_world(text: str) -> str:
            """Hello world component."""
            return text

        @v2.dsl.pipeline(
            name='hello-world', description='A simple intro pipeline'
        )
        def pipeline_hello_world(text: str = 'hi there'):
            """Hello world pipeline."""

            hello_world(text=text)

        with tempfile.TemporaryDirectory() as tempdir:
            # you can e.g. create a file here:
            temp_filepath = os.path.join(tempdir, 'hello_world_pipeline.yaml')
            v2.compiler.Compiler().compile(
                pipeline_func=pipeline_hello_world, package_path=temp_filepath
            )

            with open(temp_filepath, 'r') as f:
                yaml.safe_load(f)

    def test_import_modules(self):
        from kfp.v2 import compiler, dsl

        @dsl.pipeline(name='hello-world', description='A simple intro pipeline')
        def pipeline_hello_world(text: str = 'hi there'):
            """Hello world pipeline."""

            hello_world(text=text)

        with tempfile.TemporaryDirectory() as tempdir:
            # you can e.g. create a file here:
            temp_filepath = os.path.join(tempdir, 'hello_world_pipeline.yaml')
            compiler.Compiler().compile(
                pipeline_func=pipeline_hello_world, package_path=temp_filepath
            )

            with open(temp_filepath, 'r') as f:
                yaml.safe_load(f)

    def test_import_object(self):
        from kfp.v2.compiler import Compiler
        from kfp.v2.dsl import component, pipeline

        @component
        def hello_world(text: str) -> str:
            """Hello world component."""
            return text

        @pipeline(name='hello-world', description='A simple intro pipeline')
        def pipeline_hello_world(text: str = 'hi there'):
            """Hello world pipeline."""

            hello_world(text=text)

        with tempfile.TemporaryDirectory() as tempdir:
            # you can e.g. create a file here:
            temp_filepath = os.path.join(tempdir, 'hello_world_pipeline.yaml')
            Compiler().compile(
                pipeline_func=pipeline_hello_world, package_path=temp_filepath
            )

            with open(temp_filepath, 'r') as f:
                yaml.safe_load(f)


class TestWriteToFileTypes(parameterized.TestCase):
    pipeline_name = 'test-pipeline'

    def make_pipeline_spec(self):

        @dsl.pipeline(name=self.pipeline_name)
        def my_pipeline():
            task = dummy_op()

        return my_pipeline

    @parameterized.parameters(
        {'extension': '.yaml'},
        {'extension': '.yml'},
    )
    def test_can_write_to_yaml(self, extension):

        with tempfile.TemporaryDirectory() as tmpdir:
            pipeline_spec = self.make_pipeline_spec()

            target_file = os.path.join(tmpdir, f'result{extension}')
            compiler.Compiler().compile(
                pipeline_func=pipeline_spec, package_path=target_file
            )

            self.assertTrue(os.path.exists(target_file))
            with open(target_file) as f:
                pipeline_spec = yaml.safe_load(f)

            self.assertEqual(
                self.pipeline_name, pipeline_spec['pipelineInfo']['name']
            )

    def test_can_write_to_json(self):

        with tempfile.TemporaryDirectory() as tmpdir:
            pipeline_spec = self.make_pipeline_spec()

            target_file = os.path.join(tmpdir, 'result.json')
            with self.assertWarnsRegex(
                DeprecationWarning, r'Compiling to JSON is deprecated'
            ):
                compiler.Compiler().compile(
                    pipeline_func=pipeline_spec, package_path=target_file
                )
            with open(target_file) as f:
                pipeline_spec = json.load(f)

            self.assertEqual(
                self.pipeline_name, pipeline_spec['pipelineInfo']['name']
            )

    def test_cannot_write_to_bad_extension(self):

        with tempfile.TemporaryDirectory() as tmpdir:
            pipeline_spec = self.make_pipeline_spec()

            target_file = os.path.join(tmpdir, 'result.bad_extension')
            with self.assertRaisesRegex(
                ValueError, r'.* should end with "\.yaml".*'
            ):
                compiler.Compiler().compile(
                    pipeline_func=pipeline_spec, package_path=target_file
                )

    def test_compile_pipeline_with_default_value(self):

        with tempfile.TemporaryDirectory() as tmpdir:

            @dsl.container_component
            def producer_op(
                nodefault: str, location: str = 'us-central1', name: int = 1
            ):
                return dsl.ContainerSpec(
                    image='gcr.io/my-project/my-image:tag',
                    args=[location],
                )

            @dsl.pipeline(name='test-pipeline')
            def simple_pipeline():
                producer = producer_op(location='1', nodefault='string')

            target_json_file = os.path.join(tmpdir, 'result.json')
            compiler.Compiler().compile(
                pipeline_func=simple_pipeline, package_path=target_json_file
            )

            self.assertTrue(os.path.exists(target_json_file))
            with open(target_json_file, 'r') as f:
                f.read()

    def test_compile_fails_with_bad_pipeline_func(self):
        with self.assertRaisesRegex(
            ValueError, r'Unsupported pipeline_func type'
        ):
            compiler.Compiler().compile(
                pipeline_func=None, package_path='/tmp/pipeline.yaml'
            )


class TestCompileComponent(parameterized.TestCase):
    @parameterized.parameters(['.json', '.yaml', '.yml'])
    def test_compile_component_simple(self, extension: str):

        with tempfile.TemporaryDirectory() as tempdir:
            output_json = os.path.join(tempdir, f'component{extension}')
            compiler.Compiler().compile(
                pipeline_func=hello_world, package_path=output_json
            )
            with open(output_json, 'r') as f:
                pipeline_spec = yaml.safe_load(f)

        self.assertEqual(pipeline_spec['pipelineInfo']['name'], 'hello-world')

    def test_compile_component_two_inputs(self):

        @dsl.component
        def hello_world(text: str, integer: int) -> str:
            """Hello world component."""
            print(integer)
            return text

        with tempfile.TemporaryDirectory() as tempdir:
            output_json = os.path.join(tempdir, 'component.yaml')
            compiler.Compiler().compile(
                pipeline_func=hello_world, package_path=output_json
            )
            with open(output_json, 'r') as f:
                pipeline_spec = yaml.safe_load(f)

        self.assertEqual(
            pipeline_spec['root']['inputDefinitions']['parameters']['integer'][
                'parameterType'
            ],
            'NUMBER_INTEGER',
        )

    def test_compile_component_with_default(self):

        @dsl.component
        def hello_world(text: str = 'default_string') -> str:
            """Hello world component."""
            return text

        with tempfile.TemporaryDirectory() as tempdir:
            output_json = os.path.join(tempdir, 'component.yaml')
            compiler.Compiler().compile(
                pipeline_func=hello_world, package_path=output_json
            )
            with open(output_json, 'r') as f:
                pipeline_spec = yaml.safe_load(f)

        self.assertEqual(pipeline_spec['pipelineInfo']['name'], 'hello-world')
        self.assertEqual(
            pipeline_spec['root']['inputDefinitions']['parameters']['text'][
                'defaultValue'
            ],
            'default_string',
        )

    def test_compile_component_with_pipeline_name(self):

        @dsl.component
        def hello_world(text: str = 'default_string') -> str:
            """Hello world component."""
            return text

        with tempfile.TemporaryDirectory() as tempdir:
            output_json = os.path.join(tempdir, 'component.yaml')
            compiler.Compiler().compile(
                pipeline_func=hello_world,
                package_path=output_json,
                pipeline_name='custom-name',
            )
            with open(output_json, 'r') as f:
                pipeline_spec = yaml.safe_load(f)

        self.assertEqual(pipeline_spec['pipelineInfo']['name'], 'custom-name')

    def test_compile_component_with_pipeline_parameters_override(self):

        with tempfile.TemporaryDirectory() as tempdir:
            output_json = os.path.join(tempdir, 'component.yaml')
            compiler.Compiler().compile(
                pipeline_func=hello_world,
                package_path=output_json,
                pipeline_parameters={'text': 'override_string'},
            )
            with open(output_json, 'r') as f:
                pipeline_spec = yaml.safe_load(f)

        self.assertEqual(
            pipeline_spec['root']['inputDefinitions']['parameters']['text'][
                'defaultValue'
            ],
            'override_string',
        )

    def test_compile_container_component_simple(self):

        @dsl.container_component
        def hello_world_container() -> dsl.ContainerSpec:
            """Hello world component."""
            return dsl.ContainerSpec(
                image='python:3.11',
                command=['echo', 'hello world'],
                args=[],
            )

        with tempfile.TemporaryDirectory() as tempdir:
            output_json = os.path.join(tempdir, 'component.yaml')
            compiler.Compiler().compile(
                pipeline_func=hello_world_container,
                package_path=output_json,
                pipeline_name='hello-world-container',
            )
            with open(output_json, 'r') as f:
                pipeline_spec = yaml.safe_load(f)
        self.assertEqual(
            pipeline_spec['deploymentSpec']['executors'][
                'exec-hello-world-container'
            ]['container']['command'],
            ['echo', 'hello world'],
        )

    def test_compile_container_with_simple_io(self):

        @dsl.container_component
        def container_simple_io(text: str, output_path: dsl.OutputPath(str)):
            return dsl.ContainerSpec(
                image='python:3.11',
                command=['my_program', text],
                args=['--output_path', output_path],
            )

        with tempfile.TemporaryDirectory() as tempdir:
            output_json = os.path.join(tempdir, 'component.yaml')
            compiler.Compiler().compile(
                pipeline_func=container_simple_io,
                package_path=output_json,
                pipeline_name='container-simple-io',
            )
            with open(output_json, 'r') as f:
                pipeline_spec = yaml.safe_load(f)
        self.assertEqual(
            pipeline_spec['components']['comp-container-simple-io'][
                'inputDefinitions'
            ]['parameters']['text']['parameterType'],
            'STRING',
        )
        self.assertEqual(
            pipeline_spec['components']['comp-container-simple-io'][
                'outputDefinitions'
            ]['parameters']['output_path']['parameterType'],
            'STRING',
        )

    def test_compile_container_with_artifact_output(self):

        @dsl.container_component
        def container_with_artifact_output(
            num_epochs: int,  # also as an input
            model: dsl.Output[dsl.Model],
            model_config_path: dsl.OutputPath(str),
        ):
            return dsl.ContainerSpec(
                image='gcr.io/my-image',
                command=['sh', 'run.sh'],
                args=[
                    '--epochs',
                    num_epochs,
                    '--model_path',
                    model.uri,
                    '--model_config_path',
                    model_config_path,
                ],
            )

        with tempfile.TemporaryDirectory() as tempdir:
            output_yaml = os.path.join(tempdir, 'component.yaml')
            compiler.Compiler().compile(
                pipeline_func=container_with_artifact_output,
                package_path=output_yaml,
                pipeline_name='container-with-artifact-output',
            )
            with open(output_yaml, 'r') as f:
                pipeline_spec = yaml.safe_load(f)
        self.assertEqual(
            pipeline_spec['components']['comp-container-with-artifact-output'][
                'inputDefinitions'
            ]['parameters']['num_epochs']['parameterType'],
            'NUMBER_INTEGER',
        )
        self.assertEqual(
            pipeline_spec['components']['comp-container-with-artifact-output'][
                'outputDefinitions'
            ]['artifacts']['model']['artifactType']['schemaTitle'],
            'system.Model',
        )
        self.assertEqual(
            pipeline_spec['components']['comp-container-with-artifact-output'][
                'outputDefinitions'
            ]['parameters']['model_config_path']['parameterType'],
            'STRING',
        )
        args_to_check = pipeline_spec['deploymentSpec']['executors'][
            'exec-container-with-artifact-output'
        ]['container']['args']
        self.assertEqual(
            args_to_check[3], "{{$.outputs.artifacts['model'].uri}}"
        )
        self.assertEqual(
            args_to_check[5],
            "{{$.outputs.parameters['model_config_path'].output_file}}",
        )


class TestCompileBadInput(unittest.TestCase):
    def test_compile_non_pipeline_func(self):
        with self.assertRaisesRegex(
            ValueError, 'Unsupported pipeline_func type.'
        ):
            compiler.Compiler().compile(
                pipeline_func=lambda x: x, package_path='output.json'
            )

    def test_compile_int(self):
        with self.assertRaisesRegex(
            ValueError, 'Unsupported pipeline_func type.'
        ):
            compiler.Compiler().compile(
                pipeline_func=1, package_path='output.json'
            )


def pipeline_spec_from_file(filepath: str) -> str:
    with open(filepath, 'r') as f:
        dictionary = yaml.safe_load(f)
    return json_format.ParseDict(dictionary, pipeline_spec_pb2.PipelineSpec())


_PROJECT_ROOT = os.path.abspath(os.path.join(__file__, *([os.path.pardir] * 5)))
_TEST_DATA_DIR = os.path.join(_PROJECT_ROOT, 'test_data')


class TestReadWriteEquality(parameterized.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.runner = testing.CliRunner()

    def _test_compile(
        self,
        file_base_name: str,
        directory: str,
        fn: Optional[str] = None,
        additional_arguments: Optional[List[str]] = None,
    ) -> None:
        py_file = os.path.join(
            directory, 'sdk_compiled_pipelines', 'valid', f'{file_base_name}.py'
        )

        golden_compiled_file = os.path.join(
            directory,
            'sdk_compiled_pipelines',
            'valid',
            f'{file_base_name}.yaml',
        )

        if additional_arguments is None:
            additional_arguments = []

        function_parts = [] if fn is None else ['--function', fn]

        with tempfile.TemporaryDirectory() as tmpdir:
            generated_compiled_file = os.path.join(
                tmpdir, f'{file_base_name}.yaml'
            )

            result = self.runner.invoke(
                cli=cli.cli,
                args=[
                    'dsl',
                    'compile',
                    '--py',
                    py_file,
                    '--output',
                    generated_compiled_file,
                ]
                + function_parts
                + additional_arguments,
                catch_exceptions=False,
            )

            if result.exit_code != 0:
                print(result.output)
            self.assertEqual(result.exit_code, 0)

            compiled = load_compiled_file(generated_compiled_file)

        golden = load_compiled_file(golden_compiled_file)
        self.assertEqual(golden, compiled)

    def test_two_step_pipeline(self):
        self._test_compile(
            'two_step_pipeline',
            directory=_TEST_DATA_DIR,
            additional_arguments=[
                '--pipeline-parameters',
                '{"text":"Hello KFP!"}',
            ],
        )

    def test_two_step_pipeline_failure_parameter_parse(self):
        with self.assertRaisesRegex(
            json.decoder.JSONDecodeError, r'Unterminated string starting at:'
        ):
            self._test_compile(
                'two_step_pipeline',
                directory=_TEST_DATA_DIR,
                additional_arguments=[
                    '--pipeline-parameters',
                    '{"text":"Hello KFP!}',
                ],
            )

    def test_compile_components_not_found(self):
        with self.assertRaisesRegex(
            ValueError,
            r'Pipeline function or component "step1" not found in module two_step_pipeline\.py\.',
        ):
            self._test_compile(
                'two_step_pipeline', directory=_TEST_DATA_DIR, fn='step1'
            )

    def test_deprecation_warning(self):
        res = subprocess.run(['dsl-compile', '--help'], capture_output=True)
        self.assertIn(
            'Deprecated. Please use `kfp dsl compile` instead.)',
            res.stdout.decode('utf-8'),
        )


def ignore_kfp_version_helper(spec: Dict[str, Any]) -> Dict[str, Any]:
    """Ignores kfp sdk versioning in command.

    Takes in a YAML input and ignores the kfp sdk versioning in command
    for comparison between compiled file and goldens.
    """
    pipeline_spec = spec.get('pipelineSpec', spec)

    if 'executors' in pipeline_spec['deploymentSpec']:
        for executor in pipeline_spec['deploymentSpec']['executors']:
            pipeline_spec['deploymentSpec']['executors'][executor] = (
                yaml.safe_load(
                    re.sub(
                        r"'kfp==(\d+).(\d+).(\d+)(-[a-z]+.\d+)?'",
                        'kfp',
                        yaml.dump(
                            pipeline_spec['deploymentSpec']['executors'][
                                executor
                            ],
                            sort_keys=True,
                        ),
                    )
                )
            )
    return spec


def load_compiled_file(filename: str) -> Dict[str, Any]:
    with open(filename, 'r') as f:
        contents = yaml.safe_load(f)
        pipeline_spec = (
            contents['pipelineSpec'] if 'pipelineSpec' in contents else contents
        )
        # ignore the sdkVersion
        del pipeline_spec['sdkVersion']
        return ignore_kfp_version_helper(contents)


class TestSetRetryCompilation(unittest.TestCase):
    def test_set_retry(self):

        @dsl.pipeline(name='hello-world', description='A simple intro pipeline')
        def pipeline_hello_world(text: str = 'hi there'):
            """Hello world pipeline."""

            hello_world(text=text).set_retry(
                num_retries=3,
                backoff_duration='30s',
                backoff_factor=1.0,
                backoff_max_duration='3h',
            )

        with tempfile.TemporaryDirectory() as tempdir:
            package_path = os.path.join(tempdir, 'pipeline.yaml')
            compiler.Compiler().compile(
                pipeline_func=pipeline_hello_world, package_path=package_path
            )
            pipeline_spec = pipeline_spec_from_file(package_path)

        retry_policy = pipeline_spec.root.dag.tasks['hello-world'].retry_policy
        self.assertEqual(retry_policy.max_retry_count, 3)
        self.assertEqual(retry_policy.backoff_duration.seconds, 30)
        self.assertEqual(retry_policy.backoff_factor, 1.0)
        self.assertEqual(retry_policy.backoff_max_duration.seconds, 10800)

    def test_set_retry_with_policy(self):

        @dsl.pipeline(name='hello-world', description='A simple intro pipeline')
        def pipeline_hello_world(text: str = 'hi there'):
            """Hello world pipeline."""

            hello_world(text=text).set_retry(
                num_retries=3,
                policy='OnError',
            )

        with tempfile.TemporaryDirectory() as tempdir:
            package_path = os.path.join(tempdir, 'pipeline.yaml')
            compiler.Compiler().compile(
                pipeline_func=pipeline_hello_world, package_path=package_path
            )
            pipeline_spec = pipeline_spec_from_file(package_path)

        _Policy = pipeline_spec_pb2.PipelineTaskSpec.RetryPolicy.Policy
        retry_policy = pipeline_spec.root.dag.tasks['hello-world'].retry_policy
        self.assertEqual(retry_policy.max_retry_count, 3)
        self.assertEqual(retry_policy.policy, _Policy.POLICY_ON_ERROR)

    def test_set_retry_inside_parallel_for(self):
        # #13897 / #12389: the retry policy belongs to the task inside the
        # loop body, so each iteration retries independently.
        @dsl.pipeline
        def my_pipeline(workers: List[str] = ['A', 'B', 'C']):
            with dsl.ParallelFor(workers) as worker:
                hello_world(text=worker).set_retry(num_retries=20)

        loop_components = [
            component
            for name, component in my_pipeline.pipeline_spec.components.items()
            if name.startswith('comp-for-loop')
        ]
        self.assertEqual(len(loop_components), 1)
        retry_policy = loop_components[0].dag.tasks['hello-world'].retry_policy
        self.assertEqual(retry_policy.max_retry_count, 20)


class TestBuiltinListOfStrCompilation(unittest.TestCase):
    """#12036: builtin list[str] is accepted like typing.List[str]."""

    def test_component_input(self):
        @dsl.component
        def print_list(input_list: list[str]):
            for entry in input_list:
                print(entry)

        @dsl.pipeline
        def my_pipeline():
            print_list(input_list=['a', 'b', 'c'])

        spec = my_pipeline.pipeline_spec
        self.assertEqual(
            spec.components['comp-print-list']
            .input_definitions.parameters['input_list']
            .parameter_type,
            pipeline_spec_pb2.ParameterType.LIST,
        )

    def test_pipeline_input_with_default(self):
        @dsl.component
        def print_list(input_list: list[str]):
            for entry in input_list:
                print(entry)

        @dsl.pipeline
        def my_pipeline(input_list: list[str] = ['a', 'b', 'c']):
            print_list(input_list=input_list)

        root_input = (
            my_pipeline.pipeline_spec.root.input_definitions.parameters[
                'input_list'
            ]
        )
        self.assertEqual(
            root_input.parameter_type, pipeline_spec_pb2.ParameterType.LIST
        )
        self.assertEqual(
            json_format.MessageToDict(root_input.default_value), ['a', 'b', 'c']
        )


from google.protobuf import json_format


class TestMultipleExitHandlerCompilation(unittest.TestCase):
    def test_basic(self):

        @dsl.pipeline(name='pipeline-with-multiple-exit-handlers')
        def my_pipeline():
            first_exit_task = print_op(message='First exit task.')

            with dsl.ExitHandler(first_exit_task):
                print_op(message='Inside first exit handler.')

            second_exit_task = print_op(message='Second exit task.')
            with dsl.ExitHandler(second_exit_task):
                print_op(message='Inside second exit handler.')

        with tempfile.TemporaryDirectory() as tempdir:
            package_path = os.path.join(tempdir, 'pipeline.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_pipeline, package_path=package_path
            )
            pipeline_spec = pipeline_spec_from_file(package_path)
        # check that the exit handler dags exist
        self.assertEqual(
            pipeline_spec.components['comp-exit-handler-1']
            .dag.tasks['print-op-2']
            .inputs.parameters['message']
            .runtime_value.constant.string_value,
            'Inside first exit handler.',
        )
        self.assertEqual(
            pipeline_spec.components['comp-exit-handler-2']
            .dag.tasks['print-op-4']
            .inputs.parameters['message']
            .runtime_value.constant.string_value,
            'Inside second exit handler.',
        )
        # check that the exit handler dags are in the root dag
        self.assertIn('exit-handler-1', pipeline_spec.root.dag.tasks)
        self.assertIn('exit-handler-2', pipeline_spec.root.dag.tasks)
        # check that the exit tasks are in the root dag
        self.assertIn('print-op', pipeline_spec.root.dag.tasks)
        self.assertEqual(
            pipeline_spec.root.dag.tasks['print-op']
            .inputs.parameters['message']
            .runtime_value.constant.string_value,
            'First exit task.',
        )
        self.assertIn('print-op-3', pipeline_spec.root.dag.tasks)
        self.assertEqual(
            pipeline_spec.root.dag.tasks['print-op-3']
            .inputs.parameters['message']
            .runtime_value.constant.string_value,
            'Second exit task.',
        )

    def test_task_after_exit_handler_group(self):

        @dsl.pipeline(name='pipeline-after-exit-handler-group')
        def my_pipeline():
            exit_task = print_op(message='Exit task.')

            with dsl.ExitHandler(exit_task) as exit_group:
                print_op(message='Inside exit handler.')

            print_op(message='After exit handler.').after(exit_group)

        with tempfile.TemporaryDirectory() as tempdir:
            package_path = os.path.join(tempdir, 'pipeline.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_pipeline, package_path=package_path
            )
            pipeline_spec = pipeline_spec_from_file(package_path)

        self.assertEqual(
            list(pipeline_spec.root.dag.tasks['print-op-3'].dependent_tasks),
            ['exit-handler-1'],
        )

    def test_tasks_after_multiple_exit_handler_groups(self):

        @dsl.pipeline(name='pipeline-after-multiple-exit-handler-groups')
        def my_pipeline():
            first_exit_task = print_op(message='First exit task.')

            with dsl.ExitHandler(first_exit_task) as first_exit_group:
                print_op(message='Inside first exit handler.')

            after_first = print_op(message='After first exit handler.').after(
                first_exit_group
            )

            second_exit_task = print_op(message='Second exit task.')

            with dsl.ExitHandler(second_exit_task) as second_exit_group:
                print_op(message='Inside second exit handler.').after(
                    after_first
                )

            print_op(message='After second exit handler.').after(
                second_exit_group
            )

        with tempfile.TemporaryDirectory() as tempdir:
            package_path = os.path.join(tempdir, 'pipeline.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_pipeline, package_path=package_path
            )
            pipeline_spec = pipeline_spec_from_file(package_path)

        self.assertEqual(
            list(pipeline_spec.root.dag.tasks['print-op-3'].dependent_tasks),
            ['exit-handler-1'],
        )
        self.assertEqual(
            list(
                pipeline_spec.root.dag.tasks['exit-handler-2'].dependent_tasks
            ),
            ['print-op-3'],
        )
        self.assertEqual(
            list(pipeline_spec.root.dag.tasks['print-op-6'].dependent_tasks),
            ['exit-handler-2'],
        )

    def test_task_after_non_exit_handler_group_raises_early(self):

        with self.assertRaisesRegex(
            ValueError,
            r'"\.after\(\)" on task group "condition-[0-9]+" of type dsl\.If is not supported\. Only dsl\.ExitHandler groups can be used as \.after\(\) dependencies\.',
        ):

            @dsl.pipeline(name='pipeline-after-if-group')
            def my_pipeline(flag: str = 'foo'):
                with dsl.If(flag == 'foo') as if_group:
                    print_op(message='Inside condition.')

                print_op(message='After condition.').after(if_group)

    def test_task_after_task_inside_exit_handler_is_still_invalid(self):

        with self.assertRaisesRegex(
            compiler_utils.InvalidTopologyException,
            r'Illegal task dependency across DSL context managers\. A downstream task cannot depend on an upstream task within a dsl\.ExitHandler context unless the downstream is within that context too\. Found task print-op-3 which depends on upstream task print-op-2 within an uncommon dsl\.ExitHandler context\.',
        ):

            @dsl.pipeline(name='pipeline-after-task-inside-exit-handler')
            def my_pipeline():
                exit_task = print_op(message='Exit task.')

                with dsl.ExitHandler(exit_task):
                    inner_task = print_op(message='Inside exit handler.')

                print_op(message='After exit handler.').after(inner_task)

    def test_task_after_exit_handler_group_can_use_task_final_status(self):

        @dsl.component
        def cancel_handler(status: PipelineTaskFinalStatus):
            print(status)

        @dsl.pipeline(
            name='pipeline-after-exit-handler-group-with-task-final-status'
        )
        def my_pipeline():
            exit_task = print_op(message='Exit task.')

            with dsl.ExitHandler(exit_task) as exit_group:
                print_op(message='Inside exit handler.')

            cancel_handler().after(exit_group).ignore_upstream_failure()

        cancel_handler_task = my_pipeline.pipeline_spec.root.dag.tasks[
            'cancel-handler'
        ]
        self.assertEqual(
            list(cancel_handler_task.dependent_tasks), ['exit-handler-1']
        )
        self.assertEqual(cancel_handler_task.trigger_policy.strategy, 2)
        self.assertEqual(
            cancel_handler_task.inputs.parameters[
                'status'
            ].task_final_status.producer_task,
            'exit-handler-1',
        )

    def test_task_after_exit_handler_group_raises_on_unknown_dependency(self):

        with self.assertRaisesRegex(
            ValueError,
            r'Dependency "missing-task" does not exist as either a task or a group in the pipeline\.',
        ):

            @dsl.pipeline(
                name='pipeline-after-exit-handler-group-with-unknown-dependency'
            )
            def my_pipeline():
                downstream = print_op(message='Downstream task.')
                # Cover the compiler validation path that public .after()
                # input validation now prevents.
                downstream._task_spec.dependent_tasks.append('missing-task')

            my_pipeline.pipeline_spec

    def test_task_after_exit_handler_group_with_task_of_same_name(self):

        @dsl.component
        def exit_handler_1():
            pass

        @dsl.pipeline(name='pipeline-after-exit-handler-group-with-same-name')
        def my_pipeline():
            exit_handler_1()
            exit_task = print_op(message='Exit task.')

            with dsl.ExitHandler(exit_task) as exit_group:
                print_op(message='Inside exit handler.')

            print_op(message='After exit handler.').after(exit_group)

        root_tasks = my_pipeline.pipeline_spec.root.dag.tasks
        self.assertEqual(
            root_tasks['exit-handler-1'].component_ref.name,
            'comp-exit-handler-1',
        )
        self.assertEqual(
            root_tasks['exit-handler-2'].component_ref.name,
            'comp-exit-handler-2',
        )
        self.assertEqual(
            list(root_tasks['print-op-3'].dependent_tasks), ['exit-handler-2']
        )

    def test_dependency_name_matching_task_and_group_raises(self):
        pipeline = types.SimpleNamespace(tasks={'exit-handler-1': object()})

        with self.assertRaisesRegex(
            ValueError, r'Ambiguous dependency name "exit-handler-1"\.'
        ):
            compiler_utils._resolve_dependency_name_to_group_or_task(
                dependency_name='exit-handler-1',
                pipeline=pipeline,
                group_name_to_group={'exit-handler-1': object()},
            )

    def test_nested_unsupported(self):

        with self.assertRaisesRegex(
            ValueError,
            r'ExitHandler can only be used within the outermost scope of a pipeline function definition\.',
        ):

            @dsl.pipeline(name='pipeline-with-multiple-exit-handlers')
            def my_pipeline():
                first_exit_task = print_op(message='First exit task.')

                with dsl.ExitHandler(first_exit_task):
                    print_op(message='Inside first exit handler.')

                    second_exit_task = print_op(message='Second exit task.')
                    with dsl.ExitHandler(second_exit_task):
                        print_op(message='Inside second exit handler.')


@dsl.component
def condition() -> int:
    return 1


@dsl.component
def work(msg: str):
    print(msg)


class TestTaskAndGroupNameCollisions(unittest.TestCase):
    """Tasks whose component names match generated group names, such as
    condition-2 or for-loop-2, must not replace or merge with the group."""

    def assert_names_unique(self, pipeline_spec):
        names = list(pipeline_spec.root.dag.tasks)
        for component in pipeline_spec.components.values():
            names.extend(component.dag.tasks)
        duplicates = [
            name
            for name, count in collections.Counter(names).items()
            if count > 1
        ]
        self.assertEqual(duplicates, [])

    def assert_dag_inputs_declared(self, pipeline_spec):
        components = [pipeline_spec.root] + list(
            pipeline_spec.components.values()
        )
        for component in components:
            declared = set(component.input_definitions.parameters)
            for task_name, task in component.dag.tasks.items():
                for spec in task.inputs.parameters.values():
                    if spec.component_input_parameter:
                        self.assertIn(
                            spec.component_input_parameter, declared, task_name
                        )

    def test_task_named_like_later_if_group(self):

        @dsl.pipeline
        def my_pipeline():
            c = condition()
            with dsl.If(c.output == 1):
                work(msg='branch-one')
            with dsl.If(c.output == 2):
                work(msg='branch-two')
            condition()

        spec = my_pipeline.pipeline_spec
        root_tasks = spec.root.dag.tasks
        self.assertEqual(
            sorted(root_tasks),
            ['condition', 'condition-1', 'condition-2', 'condition-3'],
        )
        self.assertIn(
            '== 1', root_tasks['condition-1'].trigger_policy.condition
        )
        self.assertIn(
            '== 2', root_tasks['condition-2'].trigger_policy.condition
        )
        branch_two = spec.components[
            root_tasks['condition-2'].component_ref.name
        ]
        self.assertEqual(
            branch_two.dag.tasks['work-2']
            .inputs.parameters['msg']
            .runtime_value.constant.string_value,
            'branch-two',
        )
        self.assertTrue(
            spec.components[
                root_tasks['condition-3'].component_ref.name
            ].executor_label
        )
        self.assert_names_unique(spec)

    def test_dag_entry_is_never_overwritten(self):
        # Simulate a collision that the DSL naming layer failed to prevent.
        with mock.patch.object(
            pipeline_context.Pipeline, 'get_group_names', return_value=[]
        ):
            with self.assertRaisesRegex(
                ValueError, r'Duplicate task or group name "condition-2"'
            ):

                @dsl.pipeline
                def my_pipeline():
                    c = condition()
                    with dsl.If(c.output == 1):
                        work(msg='branch-one')
                    with dsl.If(c.output == 2):
                        work(msg='branch-two')
                    condition()

    def test_task_named_like_parallel_for_group(self):

        @dsl.component
        def for_loop_2():
            pass

        @dsl.pipeline
        def my_pipeline():
            with dsl.ParallelFor(['a', 'b']) as item:
                work(msg=item)
            for_loop_2()

        spec = my_pipeline.pipeline_spec
        root_tasks = spec.root.dag.tasks
        self.assertEqual(sorted(root_tasks), ['for-loop-2', 'for-loop-2-2'])
        loop = root_tasks['for-loop-2']
        self.assertEqual(loop.parameter_iterator.items.raw, '["a", "b"]')
        self.assertIn(
            'work', spec.components[loop.component_ref.name].dag.tasks
        )
        self.assertTrue(
            spec.components[
                root_tasks['for-loop-2-2'].component_ref.name
            ].executor_label
        )

    def test_task_named_like_exit_handler_group(self):

        @dsl.component
        def exit_handler_1():
            pass

        @dsl.pipeline
        def my_pipeline():
            cleanup = work(msg='cleanup')
            with dsl.ExitHandler(cleanup):
                work(msg='body')
            exit_handler_1()

        spec = my_pipeline.pipeline_spec
        root_tasks = spec.root.dag.tasks
        self.assertEqual(
            sorted(root_tasks), ['exit-handler-1', 'exit-handler-1-2', 'work']
        )
        body = spec.components[root_tasks['exit-handler-1'].component_ref.name]
        self.assertIn('work-2', body.dag.tasks)
        self.assertTrue(
            spec.components[
                root_tasks['exit-handler-1-2'].component_ref.name
            ].executor_label
        )

    def test_if_group_named_like_task_it_depends_on(self):

        @dsl.pipeline
        def my_pipeline():
            c = condition()
            with dsl.If(c.output == 1):
                work(msg='x')
            c2 = condition()
            with dsl.If(c2.output == 1):
                work(msg='y')

        spec = my_pipeline.pipeline_spec
        root_tasks = spec.root.dag.tasks
        self.assertEqual(
            sorted(root_tasks),
            ['condition', 'condition-1', 'condition-2', 'condition-3'],
        )
        self.assertEqual(
            list(root_tasks['condition-3'].dependent_tasks), ['condition-2']
        )
        self.assertIn(
            'pipelinechannel--condition-2-Output',
            root_tasks['condition-3'].trigger_policy.condition,
        )
        self.assert_names_unique(spec)

    def test_nested_group_named_like_task_in_other_dag(self):

        @dsl.pipeline
        def my_pipeline():
            condition()
            c2 = condition()
            with dsl.If(c2.output == 1):
                with dsl.If(c2.output == 1):
                    work(msg='inner')

        spec = my_pipeline.pipeline_spec
        root_tasks = spec.root.dag.tasks
        self.assertEqual(
            sorted(root_tasks), ['condition', 'condition-1', 'condition-2']
        )
        outer = spec.components[root_tasks['condition-1'].component_ref.name]
        self.assertEqual(len(outer.dag.tasks), 1)
        [inner_task] = outer.dag.tasks.values()
        self.assertIn(
            'work', spec.components[inner_task.component_ref.name].dag.tasks
        )

    def test_nested_group_does_not_take_inputs_of_task_with_same_name(self):

        @dsl.component
        def condition(x: int) -> int:
            return x

        @dsl.pipeline
        def my_pipeline(flag: int = 1, other: int = 5):
            condition(x=other)
            c2 = condition(x=other)
            with dsl.If(flag == 1):
                with dsl.If(flag == 1):
                    work(msg='inner')
            work(msg=f'{c2.output}')

        spec = my_pipeline.pipeline_spec
        self.assert_names_unique(spec)
        self.assert_dag_inputs_declared(spec)

    def test_elif_else_swap_with_task_of_same_name(self):

        @dsl.pipeline
        def my_pipeline():
            c = condition()
            with dsl.If(c.output == 1):
                work(msg='if')
            condition()
            with dsl.Elif(c.output == 2):
                work(msg='elif')
            with dsl.Else():
                work(msg='else')

        spec = my_pipeline.pipeline_spec
        self.assert_names_unique(spec)
        root_tasks = spec.root.dag.tasks
        branches = spec.components[
            root_tasks['condition-branches-2'].component_ref.name
        ]
        self.assertEqual(
            sorted(branches.dag.tasks),
            ['condition-1', 'condition-3', 'condition-4'],
        )
        self.assertTrue(
            spec.components[
                root_tasks['condition-2'].component_ref.name
            ].executor_label
        )

    def test_tasks_after_elif_else_avoid_group_names(self):

        @dsl.component
        def condition_branches_1():
            pass

        @dsl.pipeline
        def my_pipeline():
            c = condition()
            with dsl.If(c.output == 1):
                work(msg='if')
            with dsl.Elif(c.output == 2):
                work(msg='elif')
            with dsl.Else():
                work(msg='else')
            condition()
            condition()
            condition_branches_1()

        spec = my_pipeline.pipeline_spec
        self.assert_names_unique(spec)
        root_tasks = spec.root.dag.tasks
        self.assertEqual(
            sorted(root_tasks),
            [
                'condition',
                'condition-5',
                'condition-6',
                'condition-branches-1',
                'condition-branches-1-2',
            ],
        )
        branches = spec.components[
            root_tasks['condition-branches-1'].component_ref.name
        ]
        self.assertEqual(
            sorted(branches.dag.tasks),
            ['condition-2', 'condition-3', 'condition-4'],
        )


class TestBooleanInputCompiledCorrectly(unittest.TestCase):
    # test with default = True, may have false test successes due to protocol buffer boolean default of False
    def test_python_component(self):

        @dsl.component
        def comp(boolean: bool = True) -> bool:
            return boolean

        # test inner component interface
        self.assertEqual(
            comp.pipeline_spec.components['comp-comp']
            .input_definitions.parameters['boolean']
            .default_value.bool_value,
            True,
        )

        # test outer pipeline "wrapper" interface
        self.assertEqual(
            comp.pipeline_spec.root.input_definitions.parameters[
                'boolean'
            ].default_value.bool_value,
            True,
        )

    def test_python_component_with_overrides(self):

        @dsl.component
        def comp(boolean: bool = False) -> bool:
            return boolean

        with tempfile.TemporaryDirectory() as tmpdir:
            pipeline_spec_path = os.path.join(tmpdir, 'output.yaml')
            compiler.Compiler().compile(
                comp, pipeline_spec_path, pipeline_parameters={'boolean': True}
            )
            pipeline_spec = pipeline_spec_from_file(pipeline_spec_path)

        # test outer pipeline "wrapper" interface
        self.assertEqual(
            pipeline_spec.root.input_definitions.parameters[
                'boolean'
            ].default_value.bool_value,
            True,
        )

    def test_container_component(self):

        @dsl.container_component
        def comp(boolean: bool = True):
            return dsl.ContainerSpec(image='alpine', command=['echo', boolean])

        # test inner component interface
        self.assertEqual(
            comp.pipeline_spec.components['comp-comp']
            .input_definitions.parameters['boolean']
            .default_value.bool_value,
            True,
        )

        # test pipeline "wrapper" interface
        self.assertEqual(
            comp.pipeline_spec.root.input_definitions.parameters[
                'boolean'
            ].default_value.bool_value,
            True,
        )

    def test_container_component_with_overrides(self):

        @dsl.container_component
        def comp(boolean: bool = True):
            return dsl.ContainerSpec(image='alpine', command=['echo', boolean])

        with tempfile.TemporaryDirectory() as tmpdir:
            pipeline_spec_path = os.path.join(tmpdir, 'output.yaml')
            compiler.Compiler().compile(
                comp, pipeline_spec_path, pipeline_parameters={'boolean': True}
            )
            pipeline_spec = pipeline_spec_from_file(pipeline_spec_path)

        # test outer pipeline "wrapper" interface
        self.assertEqual(
            pipeline_spec.root.input_definitions.parameters[
                'boolean'
            ].default_value.bool_value,
            True,
        )

    def test_pipeline_no_input(self):

        @dsl.component
        def comp(boolean: bool = True) -> bool:
            return boolean

        @dsl.pipeline
        def pipeline_no_input():
            comp()

        # test inner component interface
        self.assertEqual(
            pipeline_no_input.pipeline_spec.components['comp-comp']
            .input_definitions.parameters['boolean']
            .default_value.bool_value,
            True,
        )

    def test_pipeline_with_input(self):

        @dsl.component
        def comp(boolean: bool = True) -> bool:
            return boolean

        @dsl.pipeline
        def pipeline_with_input(boolean: bool = True):
            comp(boolean=boolean)

        # test inner component interface
        self.assertEqual(
            pipeline_with_input.pipeline_spec.components['comp-comp']
            .input_definitions.parameters['boolean']
            .default_value.bool_value,
            True,
        )

        # test pipeline interface
        self.assertEqual(
            pipeline_with_input.pipeline_spec.root.input_definitions.parameters[
                'boolean'
            ].default_value.bool_value,
            True,
        )

    def test_pipeline_with_with_overrides(self):

        @dsl.component
        def comp(boolean: bool = True) -> bool:
            return boolean

        @dsl.pipeline
        def pipeline_with_input(boolean: bool = False):
            comp(boolean=boolean)

        with tempfile.TemporaryDirectory() as tmpdir:
            pipeline_spec_path = os.path.join(tmpdir, 'output.yaml')
            compiler.Compiler().compile(
                pipeline_with_input,
                pipeline_spec_path,
                pipeline_parameters={'boolean': True},
            )
            pipeline_spec = pipeline_spec_from_file(pipeline_spec_path)

        # test inner component interface
        self.assertEqual(
            pipeline_spec.components['comp-comp']
            .input_definitions.parameters['boolean']
            .default_value.bool_value,
            True,
        )

        # test pipeline interface
        self.assertEqual(
            pipeline_spec.root.input_definitions.parameters[
                'boolean'
            ].default_value.bool_value,
            True,
        )

    def test_constant_passed_to_component(self):

        @dsl.component
        def comp(boolean1: bool, boolean2: bool) -> bool:
            return boolean1

        @dsl.pipeline
        def my_pipeline():
            comp(boolean1=True, boolean2=False)

        with tempfile.TemporaryDirectory() as tmpdir:
            pipeline_spec_path = os.path.join(tmpdir, 'output.yaml')
            compiler.Compiler().compile(my_pipeline, pipeline_spec_path)
            pipeline_spec = pipeline_spec_from_file(pipeline_spec_path)
        self.assertTrue(
            pipeline_spec.root.dag.tasks['comp']
            .inputs.parameters['boolean1']
            .runtime_value.constant.bool_value
        )
        self.assertFalse(
            pipeline_spec.root.dag.tasks['comp']
            .inputs.parameters['boolean2']
            .runtime_value.constant.bool_value
        )


class TestTopologyValidation(unittest.TestCase):
    def test_invalid_condition_1(self):

        with self.assertRaisesRegex(
            compiler_utils.InvalidTopologyException,
            r'Illegal task dependency across DSL context managers\. A downstream task cannot depend on an upstream task within a dsl\.Condition context unless the downstream is within that context too\. Found task print-and-return-2 which depends on upstream task print-and-return within an uncommon dsl\.Condition context\.',
        ):

            @dsl.pipeline
            def my_pipeline(foo: str):
                with dsl.Condition(foo == 'bar'):
                    one = print_and_return(text='foo')
                # one may never execute. so one.output is not available
                two = print_and_return(text=one.output)

    def test_invalid_condition_2(self):
        with self.assertRaisesRegex(
            compiler_utils.InvalidTopologyException,
            r'Illegal task dependency across DSL context managers\. A downstream task cannot depend on an upstream task within a dsl\.Condition context unless the downstream is within that context too\. Found task print-and-return-2 which depends on upstream task print-and-return within an uncommon dsl\.Condition context\.',
        ):

            @dsl.pipeline
            def my_pipeline(foo: str):
                with dsl.Condition(foo == 'bar'):
                    one = print_and_return(text='foo')
                # one may never execute. in that case, how should two be handled?
                two = print_and_return(text='baz').after(one)

    def test_invalid_condition_3(self):
        with self.assertRaisesRegex(
            compiler_utils.InvalidTopologyException,
            r'Illegal task dependency across DSL context managers\. A downstream task cannot depend on an upstream task within a dsl\.Condition context unless the downstream is within that context too\. Found task print-and-return-2 which depends on upstream task print-and-return within an uncommon dsl\.Condition context\.',
        ):

            @dsl.pipeline
            def my_pipeline(foo: str):
                with dsl.Condition(foo == 'bar'):
                    with dsl.Condition(foo == 'bar'):
                        one = print_and_return(text='foo')
                    # one may never execute. in that case, how should two be handled?
                    two = print_and_return(text='baz').after(one)

    def test_invalid_condition_4(self):
        with self.assertRaisesRegex(
            compiler_utils.InvalidTopologyException,
            r'Illegal task dependency across DSL context managers\. A downstream task cannot depend on an upstream task within a dsl\.Condition context unless the downstream is within that context too\. Found task print-and-return-2 which depends on upstream task print-and-return within an uncommon dsl\.Condition context\.',
        ):

            @dsl.pipeline
            def my_pipeline(foo: str):
                with dsl.Condition(foo == 'foo'):
                    one = print_and_return(text='foo')
                # even though they are at the same level of the pipeline, two cannot depend on one
                with dsl.Condition(foo == 'bar'):
                    two = print_and_return(text='bar').after(one)

    def test_valid_condition_1(self):

        @dsl.pipeline
        def my_pipeline(foo: str):
            with dsl.Condition(foo == 'bar'):
                one = print_and_return(text='foo')
                two = print_and_return(text=one.output)

        self.assertTrue(my_pipeline.pipeline_spec)

    def test_valid_condition_2(self):

        @dsl.pipeline
        def my_pipeline(foo: str):
            with dsl.Condition(foo == 'bar'):
                one = print_and_return(text='foo')
                two = print_and_return(text='baz').after(one)

        self.assertTrue(my_pipeline.pipeline_spec)

    def test_valid_condition_3(self):

        @dsl.pipeline
        def my_pipeline(foo: str):
            with dsl.Condition(foo == 'bar'):
                with dsl.Condition(foo == 'bar'):
                    one = print_and_return(text='foo')
                    two = print_and_return(text='baz').after(one)

        self.assertTrue(my_pipeline.pipeline_spec)

    def test_valid_condition_4(self):

        @dsl.pipeline
        def my_pipeline(foo: str):
            with dsl.Condition(foo == 'bar'):
                one = print_and_return(text='foo')
                with dsl.Condition(foo == 'bar'):
                    two = print_and_return(text='baz').after(one)

        self.assertTrue(my_pipeline.pipeline_spec)

    def test_invalid_exithandler_1(self):
        with self.assertRaisesRegex(
            compiler_utils.InvalidTopologyException,
            r'Illegal task dependency across DSL context managers\. A downstream task cannot depend on an upstream task within a dsl\.ExitHandler context unless the downstream is within that context too\. Found task print-and-return-3 which depends on upstream task print-and-return-2 within an uncommon dsl\.ExitHandler context\.',
        ):

            @dsl.pipeline
            def my_pipeline(foo: str):
                exit_task = print_and_return(text='foo')
                with dsl.ExitHandler(exit_task=exit_task):
                    one = print_and_return(text='foo')
                # cannot depend on task in exit handler
                two = print_and_return(text=one.output)

    def test_invalid_exithandler_2(self):
        with self.assertRaisesRegex(
            compiler_utils.InvalidTopologyException,
            r'Illegal task dependency across DSL context managers\. A downstream task cannot depend on an upstream task within a dsl\.ExitHandler context unless the downstream is within that context too\. Found task print-and-return-3 which depends on upstream task print-and-return-2 within an uncommon dsl\.ExitHandler context\.',
        ):

            @dsl.pipeline
            def my_pipeline(foo: str):
                exit_task = print_and_return(text='foo')
                with dsl.ExitHandler(exit_task=exit_task):
                    one = print_and_return(text='foo')
                # cannot depend on task in exit handler
                two = print_and_return(text='baz').after(one)

    def test_invalid_exithandler_3(self):
        with self.assertRaisesRegex(
            compiler_utils.InvalidTopologyException,
            r'Illegal task dependency across DSL context managers\. A downstream task cannot depend on an upstream task within a dsl\.ExitHandler context unless the downstream is within that context too\. Found task print-and-return-3 which depends on upstream task print-and-return-2 within an uncommon dsl\.ExitHandler context\.',
        ):

            @dsl.pipeline
            def my_pipeline(foo: str):
                exit_task = print_and_return(text='foo')
                with dsl.ExitHandler(exit_task=exit_task):
                    one = print_and_return(text='foo')
                with dsl.Condition(foo == 'bar'):
                    # cannot depend on task in exit handler
                    two = print_and_return(text=one.output)

    def test_invalid_exithandler_4(self):

        with self.assertRaisesRegex(
            compiler_utils.InvalidTopologyException,
            r'Illegal task dependency across DSL context managers\. A downstream task cannot depend on an upstream task within a dsl\.ExitHandler context unless the downstream is within that context too\. Found task print-and-return-4 which depends on upstream task print-and-return-2 within an uncommon dsl.ExitHandler context\.',
        ):

            @dsl.pipeline
            def my_pipeline():
                exit_task_1 = print_and_return(text='foo')
                with dsl.ExitHandler(exit_task_1):
                    one = print_and_return(text='bar')

                exit_task_2 = print_and_return(text='baz')
                with dsl.ExitHandler(exit_task_2):
                    # even though they are at the same level of the pipeline, two cannot depend on one
                    two = print_and_return(text='bat').after(one)

    def test_valid_exithandler_1(self):

        @dsl.pipeline
        def my_pipeline(foo: str):
            exit_task = print_and_return(text='foo')
            with dsl.ExitHandler(exit_task=exit_task):
                one = print_and_return(text='foo')
                two = print_and_return(text=one.output)

        self.assertTrue(my_pipeline.pipeline_spec)

    def test_valid_exithandler_2(self):

        @dsl.pipeline
        def my_pipeline(foo: str):
            exit_task = print_and_return(text='foo')
            with dsl.ExitHandler(exit_task=exit_task):
                one = print_and_return(text='foo')
                two = print_and_return(text='baz').after(one)

        self.assertTrue(my_pipeline.pipeline_spec)

    def test_invalid_parallelfor_1(self):
        with self.assertRaisesRegex(
            compiler_utils.InvalidTopologyException,
            r'Illegal task dependency across DSL context managers\. A downstream task cannot depend on an upstream task within a dsl\.ParallelFor context unless the downstream is within that context too or the outputs are begin fanned-in to a list using dsl\.Collected\. Found task print-and-return-2 which depends on upstream task print-and-return within an uncommon dsl\.ParallelFor context\.',
        ):

            @dsl.pipeline
            def my_pipeline():
                with dsl.ParallelFor([1, 2, 3]):
                    one = print_and_return(text='foo')
                # requires dsl.Collected
                two = print_and_return(text=one.output)

    def test_invalid_parallelfor_2(self):
        with self.assertRaisesRegex(
            compiler_utils.InvalidTopologyException,
            r'Illegal task dependency across DSL context managers\. A downstream task cannot depend on an upstream task within a dsl\.ParallelFor context unless the downstream is within that context too or the outputs are begin fanned-in to a list using dsl\.Collected\. Found task print-and-return-2 which depends on upstream task print-and-return within an uncommon dsl\.ParallelFor context\.',
        ):

            @dsl.pipeline
            def my_pipeline(text: str):
                with dsl.ParallelFor([1, 2, 3]):
                    one = print_and_return(text='foo')
                # requires dsl.Collected
                with dsl.Condition(text == 'foo'):
                    # it shouldn't matter if print_and_return is nested in a condition
                    # it still needs dsl.Collected
                    two = print_and_return(text=one.output)

    def test_invalid_parallelfor_3(self):
        with self.assertRaisesRegex(
            compiler_utils.InvalidTopologyException,
            r'Illegal task dependency across DSL context managers\. A downstream task cannot depend on an upstream task within a dsl\.ParallelFor context unless the downstream is within that context too or the outputs are begin fanned-in to a list using dsl\.Collected\. Found task print-and-return-2 which depends on upstream task print-and-return within an uncommon dsl\.ParallelFor context\.',
        ):

            @dsl.pipeline
            def my_pipeline():
                with dsl.ParallelFor([1, 2, 3]):
                    one = print_and_return(text='foo')
                with dsl.ParallelFor([1, 2, 3]):
                    # requires dsl.Collected
                    two = print_and_return(text=one.output)

    def test_valid_parallelfor_1(self):

        @dsl.pipeline
        def my_pipeline():
            # first for loop will run
            with dsl.ParallelFor([1, 2, 3]) as item:
                one = print_and_return(text='foo')

            # second for loop will run after first
            with dsl.ParallelFor([1, 2, 3]) as item:
                # when calling .after on a task in an uncommon upstream loop, it refers to all instances of the task
                two = print_and_return(text='bar').after(one)

        self.assertTrue(my_pipeline.pipeline_spec)

    def test_valid_parallelfor_2(self):

        @dsl.pipeline
        def my_pipeline():
            one = print_and_return(text='foo')

            with dsl.ParallelFor([1, 2, 3]):
                # refers to only one task
                two = print_and_return(text='bar').after(one)

        self.assertTrue(my_pipeline.pipeline_spec)

    def test_valid_parallelfor_3(self):

        @dsl.pipeline
        def my_pipeline():
            with dsl.ParallelFor([1, 2, 3]):
                one = print_and_return(text='foo')
            # refers to all instances of one
            two = print_and_return(text='bar').after(one)

        self.assertTrue(my_pipeline.pipeline_spec)

    def test_valid_parallelfor_4(self):

        @dsl.pipeline
        def my_pipeline():
            with dsl.ParallelFor([1, 2, 3]):
                with dsl.ParallelFor([1, 2, 3]):
                    one = print_and_return(text='foo')
                # refers to all instances of one in the inner loop
                two = print_and_return(text='bar').after(one)

        self.assertTrue(my_pipeline.pipeline_spec)

    def test_parallelfor_with_string_interpolation_in_exithandler(self):
        # Regression test for #12390: f-string with loop item inside ExitHandler

        @dsl.component
        def exit_comp():
            print('Running exit task!')

        @dsl.pipeline
        def my_pipeline(items: List[str]):
            with dsl.ExitHandler(exit_comp()):
                with dsl.ParallelFor(items) as item:
                    print_and_return(text=f'Item: {item}')

        # 1. Root ExitHandler task passes original items list parameter
        self.assertEqual(
            my_pipeline.pipeline_spec.root.dag.tasks['exit-handler-1']
            .inputs.parameters['pipelinechannel--items']
            .component_input_parameter,
            'items',
        )

        # 2. ExitHandler component declares items without leaking loop-item
        exit_handler_inputs = my_pipeline.pipeline_spec.components[
            'comp-exit-handler-1'
        ].input_definitions.parameters
        self.assertIn('pipelinechannel--items', exit_handler_inputs)
        self.assertEqual(
            exit_handler_inputs['pipelinechannel--items'].parameter_type,
            type_utils.LIST,
        )
        self.assertNotIn(
            'pipelinechannel--items-loop-item', exit_handler_inputs
        )

        # 3. ParallelFor loop inside ExitHandler reads declared items list input
        for_loop_task = my_pipeline.pipeline_spec.components[
            'comp-exit-handler-1'
        ].dag.tasks['for-loop-2']
        self.assertEqual(
            for_loop_task.inputs.parameters[
                'pipelinechannel--items'
            ].component_input_parameter,
            'pipelinechannel--items',
        )
        self.assertEqual(
            for_loop_task.parameter_iterator.items.input_parameter,
            'pipelinechannel--items',
        )
        self.assertEqual(
            for_loop_task.parameter_iterator.item_input,
            'pipelinechannel--items-loop-item',
        )

        # 4. Consumer task inside loop resolves injected input parameter to loop-item parameter
        consumer_task = my_pipeline.pipeline_spec.components[
            'comp-for-loop-2'
        ].dag.tasks['print-and-return']
        self.assertEqual(
            consumer_task.inputs.parameters[
                'pipelinechannel--items-loop-item'
            ].component_input_parameter,
            'pipelinechannel--items-loop-item',
        )
        self.assertEqual(
            consumer_task.inputs.parameters[
                'text'
            ].runtime_value.constant.string_value,
            "Item: {{$.inputs.parameters['pipelinechannel--items-loop-item']}}",
        )

    def test_parallelfor_with_string_interpolation_task_produced_in_exithandler(
        self,
    ):

        @dsl.component
        def list_maker() -> List[str]:
            return ['a', 'b']

        @dsl.component
        def exit_comp():
            print('Running exit task!')

        @dsl.pipeline
        def my_pipeline():
            producer = list_maker()
            with dsl.ExitHandler(exit_comp()):
                with dsl.ParallelFor(producer.output) as item:
                    print_and_return(text=f'Item: {item}')

        # 1. Root ExitHandler task passes producer.output parameter from upstream list_maker task
        exit_handler_task_inputs = my_pipeline.pipeline_spec.root.dag.tasks[
            'exit-handler-1'
        ].inputs.parameters
        self.assertIn(
            'pipelinechannel--list-maker-Output', exit_handler_task_inputs
        )
        self.assertEqual(
            exit_handler_task_inputs[
                'pipelinechannel--list-maker-Output'
            ].task_output_parameter.producer_task,
            'list-maker',
        )
        self.assertEqual(
            exit_handler_task_inputs[
                'pipelinechannel--list-maker-Output'
            ].task_output_parameter.output_parameter_key,
            'Output',
        )
        # Ensure it does not request nonexistent loop item from producer
        self.assertNotIn(
            'pipelinechannel--list-maker-Output-loop-item',
            exit_handler_task_inputs,
        )

        # 2. ExitHandler component declares items list without leaking loop-item
        exit_handler_inputs = my_pipeline.pipeline_spec.components[
            'comp-exit-handler-1'
        ].input_definitions.parameters
        self.assertIn('pipelinechannel--list-maker-Output', exit_handler_inputs)
        self.assertEqual(
            exit_handler_inputs[
                'pipelinechannel--list-maker-Output'
            ].parameter_type,
            type_utils.LIST,
        )
        self.assertNotIn(
            'pipelinechannel--list-maker-Output-loop-item', exit_handler_inputs
        )

        # 3. ParallelFor loop inside ExitHandler reads declared list input
        for_loop_task = my_pipeline.pipeline_spec.components[
            'comp-exit-handler-1'
        ].dag.tasks['for-loop-2']
        self.assertEqual(
            for_loop_task.inputs.parameters[
                'pipelinechannel--list-maker-Output'
            ].component_input_parameter,
            'pipelinechannel--list-maker-Output',
        )
        self.assertEqual(
            for_loop_task.parameter_iterator.items.input_parameter,
            'pipelinechannel--list-maker-Output',
        )
        self.assertEqual(
            for_loop_task.parameter_iterator.item_input,
            'pipelinechannel--list-maker-Output-loop-item',
        )

        # 4. Consumer task inside loop resolves injected input parameter to loop-item parameter
        consumer_task = my_pipeline.pipeline_spec.components[
            'comp-for-loop-2'
        ].dag.tasks['print-and-return']
        self.assertEqual(
            consumer_task.inputs.parameters[
                'pipelinechannel--list-maker-Output-loop-item'
            ].component_input_parameter,
            'pipelinechannel--list-maker-Output-loop-item',
        )
        self.assertEqual(
            consumer_task.inputs.parameters[
                'text'
            ].runtime_value.constant.string_value,
            "Item: {{$.inputs.parameters['pipelinechannel--list-maker-Output-loop-item']}}",
        )

    def test_parallelfor_with_string_interpolation_dictionary_fields(self):
        # 1. Literal list of dicts with multiple interpolated fields
        @dsl.pipeline
        def literal_dict_pipeline():
            with dsl.ParallelFor([{'a': 'val1', 'b': 'val2'}]) as item:
                print_and_return(text=f'{item.a} and {item.b}')

        for_loop_comp = literal_dict_pipeline.pipeline_spec.components[
            'comp-for-loop-2'
        ]
        # Loop component declares only the whole item, not undeclared subvariables
        self.assertEqual(
            list(for_loop_comp.input_definitions.parameters.keys()),
            ['pipelinechannel--loop-item-param-1'],
        )

        consumer_task = for_loop_comp.dag.tasks['print-and-return']
        # Consumer task receives selectors for both fields from the declared item
        subvar_a_input = consumer_task.inputs.parameters[
            'pipelinechannel--loop-item-param-1-subvar-a'
        ]
        subvar_b_input = consumer_task.inputs.parameters[
            'pipelinechannel--loop-item-param-1-subvar-b'
        ]
        self.assertEqual(
            subvar_a_input.component_input_parameter,
            'pipelinechannel--loop-item-param-1',
        )
        self.assertEqual(
            subvar_a_input.parameter_expression_selector,
            'parseJson(string_value)["a"]',
        )
        self.assertEqual(
            subvar_b_input.component_input_parameter,
            'pipelinechannel--loop-item-param-1',
        )
        self.assertEqual(
            subvar_b_input.parameter_expression_selector,
            'parseJson(string_value)["b"]',
        )
        self.assertEqual(
            consumer_task.inputs.parameters[
                'text'
            ].runtime_value.constant.string_value,
            "{{$.inputs.parameters['pipelinechannel--loop-item-param-1-subvar-a']}} and {{$.inputs.parameters['pipelinechannel--loop-item-param-1-subvar-b']}}",
        )

        # 2. Pipeline input list of dicts inside ExitHandler
        @dsl.component
        def exit_comp():
            print('Running exit task!')

        @dsl.pipeline
        def pipeline_input_dict_pipeline(items: List[Dict]):
            with dsl.ExitHandler(exit_comp()):
                with dsl.ParallelFor(items) as item:
                    print_and_return(text=f'Field: {item.a}')

        exit_handler_inputs = (
            pipeline_input_dict_pipeline.pipeline_spec.components[
                'comp-exit-handler-1'
            ].input_definitions.parameters
        )
        self.assertIn('pipelinechannel--items', exit_handler_inputs)
        self.assertNotIn(
            'pipelinechannel--items-loop-item', exit_handler_inputs
        )
        self.assertNotIn(
            'pipelinechannel--items-loop-item-subvar-a', exit_handler_inputs
        )

        loop_comp_2 = pipeline_input_dict_pipeline.pipeline_spec.components[
            'comp-for-loop-2'
        ]
        self.assertIn(
            'pipelinechannel--items-loop-item',
            loop_comp_2.input_definitions.parameters,
        )
        self.assertNotIn(
            'pipelinechannel--items-loop-item-subvar-a',
            loop_comp_2.input_definitions.parameters,
        )

        consumer_2 = loop_comp_2.dag.tasks['print-and-return']
        subvar_input_2 = consumer_2.inputs.parameters[
            'pipelinechannel--items-loop-item-subvar-a'
        ]
        self.assertEqual(
            subvar_input_2.component_input_parameter,
            'pipelinechannel--items-loop-item',
        )
        self.assertEqual(
            subvar_input_2.parameter_expression_selector,
            'parseJson(string_value)["a"]',
        )
        self.assertEqual(
            consumer_2.inputs.parameters[
                'text'
            ].runtime_value.constant.string_value,
            "Field: {{$.inputs.parameters['pipelinechannel--items-loop-item-subvar-a']}}",
        )

        # 3. Task output list of dicts
        @dsl.component
        def list_dict_maker() -> List[Dict]:
            return [{'a': 'x', 'b': 'y'}]

        @dsl.pipeline
        def task_output_dict_pipeline():
            producer = list_dict_maker()
            with dsl.ParallelFor(producer.output) as item:
                print_and_return(text=f'{item.a}')

        producer_outputs = task_output_dict_pipeline.pipeline_spec.components[
            'comp-list-dict-maker'
        ].output_definitions.parameters
        # Real producer only outputs 'Output'
        self.assertEqual(list(producer_outputs.keys()), ['Output'])

        loop_comp_3 = task_output_dict_pipeline.pipeline_spec.components[
            'comp-for-loop-1'
        ]
        self.assertIn(
            'pipelinechannel--list-dict-maker-Output-loop-item',
            loop_comp_3.input_definitions.parameters,
        )
        self.assertNotIn(
            'pipelinechannel--list-dict-maker-Output-loop-item-subvar-a',
            loop_comp_3.input_definitions.parameters,
        )

        consumer_3 = loop_comp_3.dag.tasks['print-and-return']
        subvar_input_3 = consumer_3.inputs.parameters[
            'pipelinechannel--list-dict-maker-Output-loop-item-subvar-a'
        ]
        self.assertEqual(
            subvar_input_3.component_input_parameter,
            'pipelinechannel--list-dict-maker-Output-loop-item',
        )
        self.assertEqual(
            subvar_input_3.parameter_expression_selector,
            'parseJson(string_value)["a"]',
        )

        # 4. Enclosing Condition inside loop: scalar already exposed by ancestor
        @dsl.pipeline
        def if_inside_loop_pipeline(cond: bool = True):
            with dsl.ParallelFor([{'a': 'val1', 'b': 'val2'}]) as item:
                with dsl.If(cond == True):
                    print_and_return(text=f'{item.a} and {item.b}')

        loop_comp_4 = if_inside_loop_pipeline.pipeline_spec.components[
            'comp-for-loop-2'
        ]
        # Loop component declares only the whole item and condition param
        self.assertEqual(
            set(loop_comp_4.input_definitions.parameters.keys()),
            {'pipelinechannel--loop-item-param-1', 'pipelinechannel--cond'},
        )

        # Condition task in loop DAG selects the fields from loop-item
        cond_task_4 = loop_comp_4.dag.tasks['condition-3']
        subvar_a_cond_input = cond_task_4.inputs.parameters[
            'pipelinechannel--loop-item-param-1-subvar-a'
        ]
        subvar_b_cond_input = cond_task_4.inputs.parameters[
            'pipelinechannel--loop-item-param-1-subvar-b'
        ]
        self.assertEqual(
            subvar_a_cond_input.component_input_parameter,
            'pipelinechannel--loop-item-param-1',
        )
        self.assertEqual(
            subvar_a_cond_input.parameter_expression_selector,
            'parseJson(string_value)["a"]',
        )
        self.assertEqual(
            subvar_b_cond_input.component_input_parameter,
            'pipelinechannel--loop-item-param-1',
        )
        self.assertEqual(
            subvar_b_cond_input.parameter_expression_selector,
            'parseJson(string_value)["b"]',
        )

        # Condition component declares the exposed scalar subvars
        cond_comp_4 = if_inside_loop_pipeline.pipeline_spec.components[
            'comp-condition-3'
        ]
        self.assertIn(
            'pipelinechannel--loop-item-param-1-subvar-a',
            cond_comp_4.input_definitions.parameters,
        )
        self.assertIn(
            'pipelinechannel--loop-item-param-1-subvar-b',
            cond_comp_4.input_definitions.parameters,
        )

        # Consumer task inside condition consumes exposed scalar directly without re-applying selector
        consumer_4 = cond_comp_4.dag.tasks['print-and-return']
        self.assertEqual(
            consumer_4.inputs.parameters[
                'pipelinechannel--loop-item-param-1-subvar-a'
            ].component_input_parameter,
            'pipelinechannel--loop-item-param-1-subvar-a',
        )
        self.assertEqual(
            consumer_4.inputs.parameters[
                'pipelinechannel--loop-item-param-1-subvar-a'
            ].parameter_expression_selector,
            '',
        )
        self.assertEqual(
            consumer_4.inputs.parameters[
                'pipelinechannel--loop-item-param-1-subvar-b'
            ].component_input_parameter,
            'pipelinechannel--loop-item-param-1-subvar-b',
        )
        self.assertEqual(
            consumer_4.inputs.parameters[
                'pipelinechannel--loop-item-param-1-subvar-b'
            ].parameter_expression_selector,
            '',
        )
        self.assertEqual(
            consumer_4.inputs.parameters[
                'text'
            ].runtime_value.constant.string_value,
            "{{$.inputs.parameters['pipelinechannel--loop-item-param-1-subvar-a']}} and {{$.inputs.parameters['pipelinechannel--loop-item-param-1-subvar-b']}}",
        )

        # 5. Task output list of dicts inside Condition
        @dsl.pipeline
        def task_output_dict_inside_condition_pipeline(cond: bool = True):
            producer = list_dict_maker()
            with dsl.If(cond == True):
                with dsl.ParallelFor(producer.output) as item:
                    print_and_return(text=f'{item.a}')

        cond_comp_5 = (
            task_output_dict_inside_condition_pipeline.pipeline_spec.components[
                'comp-condition-1'
            ]
        )
        self.assertIn(
            'pipelinechannel--list-dict-maker-Output',
            cond_comp_5.input_definitions.parameters,
        )
        self.assertNotIn(
            'pipelinechannel--list-dict-maker-Output-loop-item',
            cond_comp_5.input_definitions.parameters,
        )
        self.assertNotIn(
            'pipelinechannel--list-dict-maker-Output-loop-item-subvar-a',
            cond_comp_5.input_definitions.parameters,
        )

        loop_comp_5 = (
            task_output_dict_inside_condition_pipeline.pipeline_spec.components[
                'comp-for-loop-2'
            ]
        )
        self.assertIn(
            'pipelinechannel--list-dict-maker-Output-loop-item',
            loop_comp_5.input_definitions.parameters,
        )
        self.assertNotIn(
            'pipelinechannel--list-dict-maker-Output-loop-item-subvar-a',
            loop_comp_5.input_definitions.parameters,
        )

        consumer_5 = loop_comp_5.dag.tasks['print-and-return']
        subvar_input_5 = consumer_5.inputs.parameters[
            'pipelinechannel--list-dict-maker-Output-loop-item-subvar-a'
        ]
        self.assertEqual(
            subvar_input_5.component_input_parameter,
            'pipelinechannel--list-dict-maker-Output-loop-item',
        )
        self.assertEqual(
            subvar_input_5.parameter_expression_selector,
            'parseJson(string_value)["a"]',
        )
        self.assertEqual(
            consumer_5.inputs.parameters[
                'text'
            ].runtime_value.constant.string_value,
            "{{$.inputs.parameters['pipelinechannel--list-dict-maker-Output-loop-item-subvar-a']}}",
        )

    def test_parallelfor_with_string_interpolation_task_produced_in_condition(
        self,
    ):

        @dsl.component
        def list_maker() -> List[str]:
            return ['a', 'b']

        @dsl.pipeline
        def my_pipeline(cond: bool = True):
            producer = list_maker()
            with dsl.If(cond == True):
                with dsl.ParallelFor(producer.output) as item:
                    print_and_return(text=f'Item: {item}')

        # 1. Condition task passes producer output parameter from upstream list_maker task
        cond_task_inputs = my_pipeline.pipeline_spec.root.dag.tasks[
            'condition-1'
        ].inputs.parameters
        self.assertIn('pipelinechannel--list-maker-Output', cond_task_inputs)
        self.assertEqual(
            cond_task_inputs[
                'pipelinechannel--list-maker-Output'
            ].task_output_parameter.producer_task,
            'list-maker',
        )
        self.assertEqual(
            cond_task_inputs[
                'pipelinechannel--list-maker-Output'
            ].task_output_parameter.output_parameter_key,
            'Output',
        )
        self.assertNotIn(
            'pipelinechannel--list-maker-Output-loop-item', cond_task_inputs
        )

        # 2. Condition component declares list input without leaking loop-item
        cond_inputs = my_pipeline.pipeline_spec.components[
            'comp-condition-1'
        ].input_definitions.parameters
        self.assertIn('pipelinechannel--list-maker-Output', cond_inputs)
        self.assertEqual(
            cond_inputs['pipelinechannel--list-maker-Output'].parameter_type,
            type_utils.LIST,
        )
        self.assertNotIn(
            'pipelinechannel--list-maker-Output-loop-item', cond_inputs
        )

        # 3. ParallelFor loop inside Condition reads declared list input
        for_loop_task = my_pipeline.pipeline_spec.components[
            'comp-condition-1'
        ].dag.tasks['for-loop-2']
        self.assertEqual(
            for_loop_task.inputs.parameters[
                'pipelinechannel--list-maker-Output'
            ].component_input_parameter,
            'pipelinechannel--list-maker-Output',
        )
        self.assertEqual(
            for_loop_task.parameter_iterator.items.input_parameter,
            'pipelinechannel--list-maker-Output',
        )
        self.assertEqual(
            for_loop_task.parameter_iterator.item_input,
            'pipelinechannel--list-maker-Output-loop-item',
        )

        # 4. Consumer task inside loop resolves injected input parameter to loop-item parameter
        consumer_task = my_pipeline.pipeline_spec.components[
            'comp-for-loop-2'
        ].dag.tasks['print-and-return']
        self.assertEqual(
            consumer_task.inputs.parameters[
                'pipelinechannel--list-maker-Output-loop-item'
            ].component_input_parameter,
            'pipelinechannel--list-maker-Output-loop-item',
        )
        self.assertEqual(
            consumer_task.inputs.parameters[
                'text'
            ].runtime_value.constant.string_value,
            "Item: {{$.inputs.parameters['pipelinechannel--list-maker-Output-loop-item']}}",
        )

    def _load_producer_with_colliding_output_names(self):
        # A loaded component can expose both 'Output' (a list) and
        # 'Output-loop-item' (a scalar). A loop over 'Output' creates a loop
        # argument with the same full_name as the real scalar output.
        @dsl.component
        def make() -> NamedTuple(
            'Outputs', [('Output', List[str]), ('Output_loop_item', str)]
        ):
            return (['a'], 'real')

        with tempfile.TemporaryDirectory() as tmpdir:
            path = os.path.join(tmpdir, 'make.yaml')
            compiler.Compiler().compile(make, path)
            with open(path) as f:
                text = f.read().replace('Output_loop_item', 'Output-loop-item')
        return components.load_component_from_text(text)

    def test_real_output_named_like_loop_item_outside_loop(self):
        producer_op = self._load_producer_with_colliding_output_names()

        @dsl.pipeline
        def condition_pipeline(flag: bool = True):
            producer = producer_op()
            with dsl.ParallelFor(producer.outputs['Output']) as item:
                print_and_return(text=item)
            with dsl.If(flag == True):
                print_and_return(
                    text=f'v={producer.outputs["Output-loop-item"]}'
                )

        @dsl.pipeline
        def root_task_pipeline():
            producer = producer_op()
            with dsl.ParallelFor(producer.outputs['Output']) as item:
                print_and_return(text=item)
            print_and_return(text=f'v={producer.outputs["Output-loop-item"]}')

        param = 'pipelinechannel--make-Output-loop-item'

        spec = condition_pipeline.pipeline_spec
        (cond_name,) = [
            name
            for name in spec.components
            if name.startswith('comp-condition')
        ]
        cond_task = [
            task
            for name, task in spec.root.dag.tasks.items()
            if name.startswith('condition')
        ][0]
        self.assertEqual(
            cond_task.inputs.parameters[
                param
            ].task_output_parameter.output_parameter_key,
            'Output-loop-item',
        )
        self.assertIn(
            param, spec.components[cond_name].input_definitions.parameters
        )

        spec = root_task_pipeline.pipeline_spec
        consumer = [
            task
            for name, task in spec.root.dag.tasks.items()
            if name.startswith('print-and-return')
            and param in task.inputs.parameters
        ][0]
        output = consumer.inputs.parameters[param].task_output_parameter
        self.assertEqual(output.producer_task, 'make')
        self.assertEqual(output.output_parameter_key, 'Output-loop-item')

    def test_ambiguous_loop_item_in_fstring_raises(self):
        producer_op = self._load_producer_with_colliding_output_names()
        error = r'Cannot tell whether .* ParallelFor item'

        with self.subTest('plain loop'):
            with self.assertRaisesRegex(ValueError, error):

                @dsl.pipeline
                def plain_loop():
                    producer = producer_op()
                    with dsl.ParallelFor(producer.outputs['Output']) as item:
                        print_and_return(text=f'v={item}')

                plain_loop.pipeline_spec

        with self.subTest('loop inside condition'):
            with self.assertRaisesRegex(ValueError, error):

                @dsl.pipeline
                def loop_inside_condition(flag: bool = True):
                    producer = producer_op()
                    with dsl.If(flag == True):
                        with dsl.ParallelFor(
                            producer.outputs['Output']
                        ) as item:
                            print_and_return(text=f'v={item}')

                loop_inside_condition.pipeline_spec

    def test_interpolated_item_of_nested_loops_over_same_items_raises(self):
        @dsl.component
        def show(msg: str) -> str:
            return msg

        error = r'Cannot tell which ParallelFor item'
        for use_outer in (True, False):
            with self.subTest(use_outer=use_outer):
                with self.assertRaisesRegex(ValueError, error):

                    @dsl.pipeline
                    def my_pipeline(items: List[str] = ['a']):
                        with dsl.ParallelFor(items) as outer:
                            with dsl.ParallelFor(items) as inner:
                                show(msg=f'v={outer if use_outer else inner}')

                    my_pipeline.pipeline_spec

    def test_direct_output_as_dynamic_image_with_colliding_subvar_name(self):
        @dsl.component
        def make() -> NamedTuple(
            'Outputs',
            [('Output', List[dict]), ('Output_loop_item_subvar_a', str)],
        ):
            return ([{'a': 'x'}], 'python:3.11')

        with tempfile.TemporaryDirectory() as tmpdir:
            path = os.path.join(tmpdir, 'make.yaml')
            compiler.Compiler().compile(make, path)
            with open(path) as f:
                text = f.read().replace(
                    'Output_loop_item_subvar_a', 'Output-loop-item-subvar-a'
                )
        producer_op = components.load_component_from_text(text)

        @dsl.pipeline
        def my_pipeline():
            producer = producer_op()
            with dsl.ParallelFor(producer.outputs['Output']) as item:
                print_and_return(text=item.a)
                print_and_return(text='image').set_container_image(
                    producer.outputs['Output-loop-item-subvar-a']
                )

        spec = my_pipeline.pipeline_spec
        (loop_name,) = [
            name for name in spec.components if name.startswith('comp-for-loop')
        ]
        param = 'pipelinechannel--make-Output-loop-item-subvar-a'
        self.assertIn(
            param, spec.components[loop_name].input_definitions.parameters
        )
        loop_task = [
            task
            for name, task in spec.root.dag.tasks.items()
            if name.startswith('for-loop')
        ][0]
        self.assertEqual(
            loop_task.inputs.parameters[
                param
            ].task_output_parameter.output_parameter_key,
            'Output-loop-item-subvar-a',
        )

    def test_direct_loop_item_with_colliding_output_name(self):
        producer_op = self._load_producer_with_colliding_output_names()

        @dsl.pipeline
        def my_pipeline(flag: bool = True):
            producer = producer_op()
            with dsl.If(flag == True):
                with dsl.ParallelFor(producer.outputs['Output']) as item:
                    print_and_return(text=item)

        spec = my_pipeline.pipeline_spec
        (loop_name,) = [
            name for name in spec.components if name.startswith('comp-for-loop')
        ]
        (task,) = spec.components[loop_name].dag.tasks.values()
        self.assertEqual(
            task.inputs.parameters['text'].component_input_parameter,
            'pipelinechannel--make-Output-loop-item',
        )


class TestYamlComments(unittest.TestCase):
    def test_comments_include_inputs_and_outputs_and_pipeline_name(self):

        @dsl.pipeline()
        def my_pipeline(
            sample_input1: bool = True, sample_input2: str = 'string'
        ) -> str:

            op1 = my_comp(string=sample_input2, model=sample_input1)
            result = op1.output
            return result

        with tempfile.TemporaryDirectory() as tmpdir:
            pipeline_spec_path = os.path.join(tmpdir, 'output.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_pipeline, package_path=pipeline_spec_path
            )
            with open(pipeline_spec_path, 'r+') as f:
                yaml_content = f.read()

        inputs_string = textwrap.dedent("""\
                # Inputs:
                #    sample_input1: bool [Default: True]
                #    sample_input2: str [Default: 'string']
                """)

        outputs_string = textwrap.dedent("""\
                # Outputs:
                #    Output: str
                """)

        name_string = '# Name: my-pipeline'

        self.assertIn(name_string, yaml_content)

        self.assertIn(inputs_string, yaml_content)

        self.assertIn(outputs_string, yaml_content)

    def test_no_description(self):

        @dsl.pipeline()
        def pipeline_with_no_description(
            sample_input1: bool = True, sample_input2: str = 'string'
        ) -> str:
            op1 = my_comp(string=sample_input2, model=sample_input1)
            result = op1.output
            return result

        with tempfile.TemporaryDirectory() as tmpdir:
            pipeline_spec_path = os.path.join(tmpdir, 'output.yaml')
            compiler.Compiler().compile(
                pipeline_func=pipeline_with_no_description,
                package_path=pipeline_spec_path,
            )
            with open(pipeline_spec_path, 'r+') as f:
                yaml_content = f.read()

            # load and recompile to ensure idempotent description
            loaded_pipeline = components.load_component_from_file(
                pipeline_spec_path
            )

            compiler.Compiler().compile(
                pipeline_func=loaded_pipeline, package_path=pipeline_spec_path
            )

            with open(pipeline_spec_path, 'r+') as f:
                reloaded_yaml_content = f.read()

        comment_description = '# Description:'
        self.assertNotIn(comment_description, yaml_content)
        self.assertNotIn(comment_description, reloaded_yaml_content)
        proto_description = ''
        self.assertEqual(
            pipeline_with_no_description.pipeline_spec.pipeline_info.description,
            proto_description,
        )
        self.assertEqual(
            loaded_pipeline.pipeline_spec.pipeline_info.description,
            proto_description,
        )

    def test_description_from_docstring(self):

        @dsl.pipeline()
        def pipeline_with_description(
            sample_input1: bool = True, sample_input2: str = 'string'
        ) -> str:
            """This is a description of this pipeline."""
            op1 = my_comp(string=sample_input2, model=sample_input1)
            result = op1.output
            return result

        with tempfile.TemporaryDirectory() as tmpdir:
            pipeline_spec_path = os.path.join(tmpdir, 'output.yaml')
            compiler.Compiler().compile(
                pipeline_func=pipeline_with_description,
                package_path=pipeline_spec_path,
            )
            with open(pipeline_spec_path, 'r+') as f:
                yaml_content = f.read()

            # load and recompile to ensure idempotent description
            loaded_pipeline = components.load_component_from_file(
                pipeline_spec_path
            )

            compiler.Compiler().compile(
                pipeline_func=loaded_pipeline, package_path=pipeline_spec_path
            )

            with open(pipeline_spec_path, 'r+') as f:
                reloaded_yaml_content = f.read()

        comment_description = (
            '# Description: This is a description of this pipeline.'
        )
        self.assertIn(comment_description, yaml_content)
        self.assertIn(comment_description, reloaded_yaml_content)
        proto_description = 'This is a description of this pipeline.'
        self.assertEqual(
            pipeline_with_description.pipeline_spec.pipeline_info.description,
            proto_description,
        )
        self.assertEqual(
            loaded_pipeline.pipeline_spec.pipeline_info.description,
            proto_description,
        )

    def test_description_from_decorator(self):

        @dsl.pipeline(description='Prefer this description.')
        def pipeline_with_description(
            sample_input1: bool = True, sample_input2: str = 'string'
        ) -> str:
            """Don't prefer this description."""
            op1 = my_comp(string=sample_input2, model=sample_input1)
            result = op1.output
            return result

        with tempfile.TemporaryDirectory() as tmpdir:
            pipeline_spec_path = os.path.join(tmpdir, 'output.yaml')
            compiler.Compiler().compile(
                pipeline_func=pipeline_with_description,
                package_path=pipeline_spec_path,
            )
            with open(pipeline_spec_path, 'r+') as f:
                yaml_content = f.read()

            # load and recompile to ensure idempotent description
            loaded_pipeline = components.load_component_from_file(
                pipeline_spec_path
            )

            compiler.Compiler().compile(
                pipeline_func=loaded_pipeline, package_path=pipeline_spec_path
            )

            with open(pipeline_spec_path, 'r+') as f:
                reloaded_yaml_content = f.read()

        comment_description = '# Description: Prefer this description.'
        self.assertIn(comment_description, yaml_content)
        self.assertIn(
            loaded_pipeline.pipeline_spec.pipeline_info.description,
            reloaded_yaml_content,
        )
        proto_description = 'Prefer this description.'
        self.assertEqual(
            pipeline_with_description.pipeline_spec.pipeline_info.description,
            proto_description,
        )
        self.assertEqual(
            loaded_pipeline.pipeline_spec.pipeline_info.description,
            proto_description,
        )

    def test_comments_on_pipeline_with_no_inputs_or_outputs(self):

        @dsl.pipeline()
        def pipeline_with_no_inputs() -> str:
            op1 = my_comp(string='string', model=True)
            result = op1.output
            return result

        with tempfile.TemporaryDirectory() as tmpdir:
            pipeline_spec_path = os.path.join(tmpdir, 'output.yaml')
            compiler.Compiler().compile(
                pipeline_func=pipeline_with_no_inputs,
                package_path=pipeline_spec_path,
            )

            with open(pipeline_spec_path, 'r+') as f:
                yaml_content = f.read()

        inputs_string = '# Inputs:'

        self.assertNotIn(inputs_string, yaml_content)

        @dsl.pipeline()
        def pipeline_with_no_outputs(
            sample_input1: bool = True, sample_input2: str = 'string'
        ):
            my_comp(string=sample_input2, model=sample_input1)

        with tempfile.TemporaryDirectory() as tmpdir:
            pipeline_spec_path = os.path.join(tmpdir, 'output.yaml')
            compiler.Compiler().compile(
                pipeline_func=pipeline_with_no_outputs,
                package_path=pipeline_spec_path,
            )

            with open(pipeline_spec_path, 'r+') as f:
                yaml_content = f.read()

        outputs_string = '# Outputs:'

        self.assertNotIn(outputs_string, yaml_content)

    def test_comments_follow_pattern(self):

        @dsl.pipeline()
        def my_pipeline(
            sample_input1: bool = True, sample_input2: str = 'string'
        ) -> str:
            """This is a definition of this pipeline."""
            op1 = my_comp(string=sample_input2, model=sample_input1)
            result = op1.output
            return result

        with tempfile.TemporaryDirectory() as tmpdir:
            pipeline_spec_path = os.path.join(tmpdir, 'output.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_pipeline, package_path=pipeline_spec_path
            )

            with open(pipeline_spec_path, 'r+') as f:
                yaml_content = f.read()

        pattern_sample = textwrap.dedent("""\
                # PIPELINE DEFINITION
                # Name: my-pipeline
                # Description: This is a definition of this pipeline.
                # Inputs:
                #    sample_input1: bool [Default: True]
                #    sample_input2: str [Default: 'string']
                # Outputs:
                #    Output: str
                """)

        self.assertIn(pattern_sample, yaml_content)

    def test_verbose_comment_characteristics(self):

        @dsl.component
        def output_model(metrics: Output[Model]):
            """Dummy component that outputs metrics with a random accuracy."""
            import random

            result = random.randint(0, 100)
            metrics.log_metric('accuracy', result)

        @dsl.pipeline(name='Test pipeline')
        def my_pipeline(
            sample_input1: bool,
            sample_input2: str,
            sample_input3: Input[Model],
            sample_input4: float = 3.14,
            sample_input5: list = [1],
            sample_input6: dict = {'one': 1},
            sample_input7: int = 5,
        ) -> Model:
            """This is a definition of this pipeline."""

            task = output_model()
            return task.output

        with tempfile.TemporaryDirectory() as tmpdir:
            pipeline_spec_path = os.path.join(tmpdir, 'output.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_pipeline, package_path=pipeline_spec_path
            )

            with open(pipeline_spec_path, 'r+') as f:
                yaml_content = f.read()

        predicted_comment = textwrap.dedent("""\
                # PIPELINE DEFINITION
                # Name: test-pipeline
                # Description: This is a definition of this pipeline.
                # Inputs:
                #    sample_input1: bool
                #    sample_input2: str
                #    sample_input3: system.Model
                #    sample_input4: float [Default: 3.14]
                #    sample_input5: list [Default: [1.0]]
                #    sample_input6: dict [Default: {'one': 1.0}]
                #    sample_input7: int [Default: 5.0]
                # Outputs:
                #    Output: system.Model
                """)

        self.assertIn(predicted_comment, yaml_content)

    def test_comments_on_compiled_components(self):

        @dsl.component
        def my_component(string: str, model: bool) -> str:
            """component description."""
            return string

        with tempfile.TemporaryDirectory() as tmpdir:
            pipeline_spec_path = os.path.join(tmpdir, 'output.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_component, package_path=pipeline_spec_path
            )

            with open(pipeline_spec_path, 'r+') as f:
                yaml_content = f.read()

        predicted_comment = textwrap.dedent("""\
                # PIPELINE DEFINITION
                # Name: my-component
                # Description: component description.
                # Inputs:
                #    model: bool
                #    string: str
                """)

        self.assertIn(predicted_comment, yaml_content)

        @dsl.container_component
        def my_container_component(text: str, output_path: OutputPath(str)):
            """component description."""
            return ContainerSpec(
                image='python:3.11',
                command=['my_program', text],
                args=['--output_path', output_path],
            )

        with tempfile.TemporaryDirectory() as tmpdir:
            pipeline_spec_path = os.path.join(tmpdir, 'output.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_container_component,
                package_path=pipeline_spec_path,
            )

            with open(pipeline_spec_path, 'r+') as f:
                yaml_content = f.read()

        predicted_comment = textwrap.dedent("""\
                # PIPELINE DEFINITION
                # Name: my-container-component
                # Description: component description.
                # Inputs:
                #    text: str
                """)

        self.assertIn(predicted_comment, yaml_content)

    def test_comments_idempotency(self):

        @dsl.pipeline()
        def my_pipeline(
            sample_input1: bool = True, sample_input2: str = 'string'
        ) -> str:
            """My description."""
            op1 = my_comp(string=sample_input2, model=sample_input1)
            result = op1.output
            return result

        with tempfile.TemporaryDirectory() as tmpdir:
            pipeline_spec_path = os.path.join(tmpdir, 'output.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_pipeline, package_path=pipeline_spec_path
            )
            with open(pipeline_spec_path, 'r+') as f:
                yaml_content = f.read()
            comp = components.load_component_from_file(pipeline_spec_path)
            compiler.Compiler().compile(
                pipeline_func=comp, package_path=pipeline_spec_path
            )
            with open(pipeline_spec_path, 'r+') as f:
                reloaded_yaml_content = f.read()

        predicted_comment = textwrap.dedent("""\
                # PIPELINE DEFINITION
                # Name: my-pipeline
                # Description: My description.
                # Inputs:
                #    sample_input1: bool [Default: True]
                #    sample_input2: str [Default: 'string']
                # Outputs:
                #    Output: str
                """)

        # test initial comments
        self.assertIn(predicted_comment, yaml_content)

        # test reloaded comments
        self.assertIn(predicted_comment, reloaded_yaml_content)

    def test_comment_with_multiline_docstring(self):

        @dsl.pipeline()
        def pipeline_with_multiline_definition(
            sample_input1: bool = True, sample_input2: str = 'string'
        ) -> str:
            """docstring short description.
            docstring long description. docstring long description.
            """
            op1 = my_comp(string=sample_input2, model=sample_input1)
            result = op1.output
            return result

        with tempfile.TemporaryDirectory() as tmpdir:
            pipeline_spec_path = os.path.join(tmpdir, 'output.yaml')
            compiler.Compiler().compile(
                pipeline_func=pipeline_with_multiline_definition,
                package_path=pipeline_spec_path,
            )

            with open(pipeline_spec_path, 'r+') as f:
                yaml_content = f.read()

        description_string = textwrap.dedent("""\
            # Description: docstring short description.
            #              docstring long description. docstring long description.
            """)

        self.assertIn(description_string, yaml_content)

        @dsl.pipeline()
        def pipeline_with_multiline_definition(
            sample_input1: bool = True, sample_input2: str = 'string'
        ) -> str:
            """
            docstring long description.
            docstring long description.
            docstring long description.
            """
            op1 = my_comp(string=sample_input2, model=sample_input1)
            result = op1.output
            return result

        with tempfile.TemporaryDirectory() as tmpdir:
            pipeline_spec_path = os.path.join(tmpdir, 'output.yaml')
            compiler.Compiler().compile(
                pipeline_func=pipeline_with_multiline_definition,
                package_path=pipeline_spec_path,
            )

            with open(pipeline_spec_path, 'r+') as f:
                yaml_content = f.read()

        description_string = textwrap.dedent("""\
            # Description: docstring long description.
            #              docstring long description.
            #              docstring long description.
            """)

        self.assertIn(description_string, yaml_content)

    def test_idempotency_on_comment_with_multiline_docstring(self):

        @dsl.pipeline()
        def my_pipeline(
            sample_input1: bool = True, sample_input2: str = 'string'
        ) -> str:
            """docstring short description.
            docstring long description.
            docstring long description.
            """
            op1 = my_comp(string=sample_input2, model=sample_input1)
            result = op1.output
            return result

        with tempfile.TemporaryDirectory() as tmpdir:
            pipeline_spec_path = os.path.join(tmpdir, 'output.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_pipeline, package_path=pipeline_spec_path
            )
            with open(pipeline_spec_path, 'r+') as f:
                yaml_content = f.read()
            comp = components.load_component_from_file(pipeline_spec_path)
            compiler.Compiler().compile(
                pipeline_func=comp, package_path=pipeline_spec_path
            )
            with open(pipeline_spec_path, 'r+') as f:
                reloaded_yaml_content = f.read()

        predicted_comment = textwrap.dedent("""\
                # PIPELINE DEFINITION
                # Name: my-pipeline
                # Description: docstring short description.
                #              docstring long description.
                #              docstring long description.
                # Inputs:
                #    sample_input1: bool [Default: True]
                #    sample_input2: str [Default: 'string']
                # Outputs:
                #    Output: str
                """)

        # test initial comments
        self.assertIn(predicted_comment, yaml_content)

        # test reloaded comments
        self.assertIn(predicted_comment, reloaded_yaml_content)


class TestCompileThenLoadThenUseWithOptionalInputs(unittest.TestCase):
    def test__component__param__None_default(self):

        @dsl.component
        def comp(x: Optional[int] = None):
            print(x)

        @dsl.pipeline
        def my_pipeline():
            comp()

        # test can use without args before compile
        self.assertTrue(
            my_pipeline.pipeline_spec.components['comp-comp']
            .input_definitions.parameters['x']
            .is_optional
        )

        with tempfile.TemporaryDirectory() as tmpdir:
            path = os.path.join(tmpdir, 'comp.yaml')
            compiler.Compiler().compile(comp, path)
            loaded_comp = components.load_component_from_file(path)

        @dsl.pipeline
        def my_pipeline():
            loaded_comp()

        # test can use without args after compile and load
        self.assertTrue(
            my_pipeline.pipeline_spec.components['comp-comp']
            .input_definitions.parameters['x']
            .is_optional
        )

    def test__component__param__non_None_default(self):

        @dsl.component
        def comp(x: int = 1):
            print(x)

        @dsl.pipeline
        def my_pipeline():
            comp()

        self.assertIn('comp-comp', my_pipeline.pipeline_spec.components.keys())

        with tempfile.TemporaryDirectory() as tmpdir:
            path = os.path.join(tmpdir, 'comp.yaml')
            compiler.Compiler().compile(comp, path)
            loaded_comp = components.load_component_from_file(path)

        @dsl.pipeline
        def my_pipeline():
            loaded_comp()

        self.assertTrue(
            my_pipeline.pipeline_spec.components['comp-comp']
            .input_definitions.parameters['x']
            .is_optional
        )

    def test__pipeline__param__None_default(self):

        @dsl.component
        def comp(x: Optional[int] = None):
            print(x)

        @dsl.pipeline
        def inner_pipeline(x: Optional[int] = None):
            comp(x=x)

        @dsl.pipeline
        def my_pipeline():
            inner_pipeline()

        self.assertTrue(
            my_pipeline.pipeline_spec.components['comp-comp']
            .input_definitions.parameters['x']
            .is_optional
        )
        self.assertTrue(
            my_pipeline.pipeline_spec.components['comp-inner-pipeline']
            .input_definitions.parameters['x']
            .is_optional
        )

        with tempfile.TemporaryDirectory() as tmpdir:
            path = os.path.join(tmpdir, 'comp.yaml')
            compiler.Compiler().compile(inner_pipeline, path)
            loaded_comp = components.load_component_from_file(path)

        @dsl.pipeline
        def my_pipeline():
            loaded_comp()

        self.assertTrue(
            my_pipeline.pipeline_spec.components['comp-comp']
            .input_definitions.parameters['x']
            .is_optional
        )
        self.assertTrue(
            my_pipeline.pipeline_spec.components['comp-inner-pipeline']
            .input_definitions.parameters['x']
            .is_optional
        )

    def test__pipeline__param__non_None_default(self):

        @dsl.component
        def comp(x: Optional[int] = None):
            print(x)

        @dsl.pipeline
        def inner_pipeline(x: int = 1):
            comp(x=x)

        @dsl.pipeline
        def my_pipeline():
            inner_pipeline()

        self.assertTrue(
            my_pipeline.pipeline_spec.components['comp-comp']
            .input_definitions.parameters['x']
            .is_optional
        )
        self.assertTrue(
            my_pipeline.pipeline_spec.components['comp-inner-pipeline']
            .input_definitions.parameters['x']
            .is_optional
        )

        with tempfile.TemporaryDirectory() as tmpdir:
            path = os.path.join(tmpdir, 'comp.yaml')
            compiler.Compiler().compile(inner_pipeline, path)
            loaded_comp = components.load_component_from_file(path)

        @dsl.pipeline
        def my_pipeline():
            loaded_comp()

        self.assertTrue(
            my_pipeline.pipeline_spec.components['comp-comp']
            .input_definitions.parameters['x']
            .is_optional
        )
        self.assertTrue(
            my_pipeline.pipeline_spec.components['comp-inner-pipeline']
            .input_definitions.parameters['x']
            .is_optional
        )

    def test__component__artifact(self):

        @dsl.component
        def comp(x: Optional[Input[Artifact]] = None):
            print(x)

        @dsl.pipeline
        def my_pipeline():
            comp()

        self.assertTrue(
            my_pipeline.pipeline_spec.components['comp-comp']
            .input_definitions.artifacts['x']
            .is_optional
        )

        with tempfile.TemporaryDirectory() as tmpdir:
            path = os.path.join(tmpdir, 'comp.yaml')
            compiler.Compiler().compile(comp, path)
            loaded_comp = components.load_component_from_file(path)

        @dsl.pipeline
        def my_pipeline():
            loaded_comp()

        self.assertTrue(
            my_pipeline.pipeline_spec.components['comp-comp']
            .input_definitions.artifacts['x']
            .is_optional
        )

    def test__pipeline__artifact(self):

        @dsl.component
        def comp(x: Optional[Input[Artifact]] = None):
            print(x)

        @dsl.pipeline
        def inner_pipeline(x: Optional[Input[Artifact]] = None):
            comp(x=x)

        @dsl.pipeline
        def my_pipeline():
            inner_pipeline()

        self.assertTrue(
            my_pipeline.pipeline_spec.components['comp-comp']
            .input_definitions.artifacts['x']
            .is_optional
        )

        with tempfile.TemporaryDirectory() as tmpdir:
            path = os.path.join(tmpdir, 'comp.yaml')
            compiler.Compiler().compile(comp, path)
            loaded_comp = components.load_component_from_file(path)

        @dsl.pipeline
        def my_pipeline():
            loaded_comp()

        self.assertTrue(
            my_pipeline.pipeline_spec.components['comp-comp']
            .input_definitions.artifacts['x']
            .is_optional
        )


class TestCompileOptionalArtifacts(unittest.TestCase):
    def test_python_comp(self):

        @dsl.component
        def comp(x: Optional[Input[Artifact]] = None):
            print(x)

        artifact_spec_from_root = (
            comp.pipeline_spec.root.input_definitions.artifacts['x']
        )
        self.assertTrue(artifact_spec_from_root.is_optional)

        artifact_spec_from_comp = comp.pipeline_spec.components[
            'comp-comp'
        ].input_definitions.artifacts['x']
        self.assertTrue(artifact_spec_from_comp.is_optional)

    def test_python_comp_with_model(self):

        @dsl.component
        def comp(x: Optional[Input[Model]] = None):
            print(x)

        artifact_spec_from_root = (
            comp.pipeline_spec.root.input_definitions.artifacts['x']
        )
        self.assertTrue(artifact_spec_from_root.is_optional)

        artifact_spec_from_comp = comp.pipeline_spec.components[
            'comp-comp'
        ].input_definitions.artifacts['x']
        self.assertTrue(artifact_spec_from_comp.is_optional)

    def test_python_comp_without_optional_type_modifier(self):

        @dsl.component
        def comp(x: Input[Model] = None):
            print(x)

        artifact_spec_from_root = (
            comp.pipeline_spec.root.input_definitions.artifacts['x']
        )
        self.assertTrue(artifact_spec_from_root.is_optional)

        artifact_spec_from_comp = comp.pipeline_spec.components[
            'comp-comp'
        ].input_definitions.artifacts['x']
        self.assertTrue(artifact_spec_from_comp.is_optional)

    def test_container_comp(self):

        @dsl.container_component
        def comp(x: Optional[Input[Artifact]] = None):
            return dsl.ContainerSpec(
                image='alpine',
                command=[
                    dsl.IfPresentPlaceholder(
                        input_name='x',
                        then=['echo', x.uri],
                        else_=['echo', 'No artifact provided!'],
                    )
                ],
            )

        artifact_spec_from_root = (
            comp.pipeline_spec.root.input_definitions.artifacts['x']
        )
        self.assertTrue(artifact_spec_from_root.is_optional)

        artifact_spec_from_comp = comp.pipeline_spec.components[
            'comp-comp'
        ].input_definitions.artifacts['x']
        self.assertTrue(artifact_spec_from_comp.is_optional)

    def test_pipeline(self):

        @dsl.pipeline
        def my_pipeline(x: Optional[Input[Artifact]] = None):
            print_hello()

        artifact_spec_from_root = (
            my_pipeline.pipeline_spec.root.input_definitions.artifacts['x']
        )
        self.assertTrue(artifact_spec_from_root.is_optional)

    def test_pipeline_without_optional_type_modifier(self):

        @dsl.pipeline
        def my_pipeline(x: Input[Artifact] = None):
            print_hello()

        artifact_spec_from_root = (
            my_pipeline.pipeline_spec.root.input_definitions.artifacts['x']
        )
        self.assertTrue(artifact_spec_from_root.is_optional)

    def test_pipeline_and_inner_component_together(self):

        @dsl.component
        def comp(x: Optional[Input[Model]] = None):
            print(x)

        @dsl.pipeline
        def my_pipeline(x: Optional[Input[Artifact]] = None):
            comp()

        artifact_spec_from_root = (
            my_pipeline.pipeline_spec.root.input_definitions.artifacts['x']
        )
        self.assertTrue(artifact_spec_from_root.is_optional)

        artifact_spec_from_comp = my_pipeline.pipeline_spec.components[
            'comp-comp'
        ].input_definitions.artifacts['x']
        self.assertTrue(artifact_spec_from_comp.is_optional)

    def test_invalid_default_comp(self):
        with self.assertRaisesRegex(
            ValueError,
            'Optional Input artifacts may only have default value None',
        ):

            @dsl.component
            def comp(x: Optional[Input[Model]] = 1):
                print(x)

        with self.assertRaisesRegex(
            ValueError,
            'Optional Input artifacts may only have default value None',
        ):

            @dsl.component
            def comp(
                x: Optional[Input[Model]] = Model(name='', uri='', metadata={}),
            ):
                print(x)

    def test_invalid_default_pipeline(self):

        @dsl.component
        def comp():
            print('hello')

        with self.assertRaisesRegex(
            ValueError,
            'Optional Input artifacts may only have default value None',
        ):

            @dsl.pipeline
            def my_pipeline(x: Input[Artifact] = 1):
                comp()

        with self.assertRaisesRegex(
            ValueError,
            'Optional Input artifacts may only have default value None',
        ):

            @dsl.pipeline
            def my_pipeline(
                x: Input[Artifact] = Artifact(name='', uri='', metadata={}),
            ):
                comp()


class TestCrossTasksGroupFanInCollection(unittest.TestCase):
    def test_correct_subdag_return_type(self):

        @dsl.component
        def add(nums: List[int]) -> int:
            return sum(nums)

        @dsl.pipeline
        def math_pipeline() -> int:
            with dsl.ParallelFor([1, 2, 3]) as v:
                t = double(num=v)

            return add(nums=dsl.Collected(t.output)).output

        self.assertEqual(
            math_pipeline.pipeline_spec.components['comp-for-loop-2']
            .output_definitions.parameters['pipelinechannel--double-Output']
            .parameter_type,
            type_utils.LIST,
        )

    def test_missing_collected_with_correct_annotation(self):

        with self.assertRaisesRegex(
            type_utils.InconsistentTypeException,
            "Argument type 'NUMBER_INTEGER' is incompatible with the input type 'LIST'",
        ):

            @dsl.pipeline
            def math_pipeline() -> int:
                with dsl.ParallelFor([1, 2, 3]) as v:
                    t = double(num=v)

                return add(nums=t.output).output

    def test_missing_collected_with_incorrect_annotation(self):

        @dsl.component
        def add(nums: int) -> int:
            return nums

        # the annotation is incorrect, but the user didn't use dsl.Collected
        with self.assertRaisesRegex(
            compiler_utils.InvalidTopologyException,
            r'Illegal task dependency across DSL context managers\. A downstream task cannot depend on an upstream task within a dsl\.ParallelFor context unless the downstream is within that context too or the outputs are begin fanned-in to a list using dsl\.Collected\. Found task add which depends on upstream task double within an uncommon dsl\.ParallelFor context\.',
        ):

            @dsl.pipeline
            def math_pipeline() -> int:
                with dsl.ParallelFor([1, 2, 3]) as v:
                    t = double(num=v)

                return add(nums=t.output).output

    def test_producer_condition_legal2(self):

        @dsl.pipeline
        def my_pipeline(a: str):
            with dsl.ParallelFor([1, 2, 3]) as v:
                with dsl.Condition(v == 1):
                    t = double(num=v)

            with dsl.Condition(a == 'a'):
                x = add(nums=dsl.Collected(t.output))

    def test_producer_condition_illegal1(self):

        with self.assertRaisesRegex(
            compiler_utils.InvalidTopologyException,
            r'Illegal task dependency across DSL context managers\. When using dsl\.Collected to fan-in outputs from a task within a dsl\.ParallelFor context, the dsl\.ParallelFor context manager cannot be nested within a dsl.Condition context manager unless the consumer task is too\. Task add consumes from double within a dsl\.Condition context\.',
        ):

            @dsl.pipeline
            def my_pipeline(a: str = '', b: str = ''):
                with dsl.Condition(a == 'a'):
                    with dsl.ParallelFor([1, 2, 3]) as v:
                        t = double(num=v)

                with dsl.Condition(b == 'b'):
                    x = add(nums=dsl.Collected(t.output))

    def test_producer_condition_illegal2(self):

        with self.assertRaisesRegex(
            compiler_utils.InvalidTopologyException,
            r'Illegal task dependency across DSL context managers\. When using dsl\.Collected to fan-in outputs from a task within a dsl\.ParallelFor context, the dsl\.ParallelFor context manager cannot be nested within a dsl\.Condition context manager unless the consumer task is too\. Task add consumes from double within a dsl\.Condition context\.',
        ):

            @dsl.pipeline
            def my_pipeline(a: str = ''):
                with dsl.Condition(a == 'a'):
                    with dsl.ParallelFor([1, 2, 3]) as v:
                        t = double(num=v)
                add(nums=dsl.Collected(t.output))

    def test_producer_exit_handler_illegal1(self):

        @dsl.component
        def exit_comp():
            print('Running exit task!')

        with self.assertRaisesRegex(
            compiler_utils.InvalidTopologyException,
            r'Illegal task dependency across DSL context managers\. When using dsl\.Collected to fan-in outputs from a task within a dsl\.ParallelFor context, the dsl\.ParallelFor context manager cannot be nested within a dsl\.ExitHandler context manager unless the consumer task is too\. Task add consumes from double within a dsl\.ExitHandler context\.',
        ):

            @dsl.pipeline
            def my_pipeline():
                with dsl.ExitHandler(exit_comp()):
                    with dsl.ParallelFor([1, 2, 3]) as v:
                        t = double(num=v)
                add(nums=dsl.Collected(t.output))

    def test_parallelfor_nested_legal_params1(self):

        @dsl.component
        def add_two_ints(num1: int, num2: int) -> int:
            return num1 + num2

        @dsl.component
        def add(nums: List[List[int]]) -> int:
            import itertools

            return sum(itertools.chain(*nums))

        @dsl.pipeline
        def my_pipeline():
            with dsl.ParallelFor([1, 2, 3]) as v1:
                with dsl.ParallelFor([1, 2, 3]) as v2:
                    t = add_two_ints(num1=v1, num2=v2)

            x = add(nums=dsl.Collected(t.output))

    def test_parallel_for_custom_name_with_collected(self):
        """Verifies that passing a custom name= to dsl.ParallelFor preserves
        display name in task_info while downstream collected tasks reference
        the stable DAG key."""

        @dsl.component
        def echo(item: str) -> str:
            return item

        @dsl.component
        def collect(items: list) -> str:
            return str(items)

        @dsl.pipeline
        def my_pipeline():
            with dsl.ParallelFor(
                items=['a', 'b'], name='My custom Loop'
            ) as item:
                work = echo(item=item)
            collect(items=dsl.Collected(work.output))

        tasks = my_pipeline.pipeline_spec.root.dag.tasks

        # 1. UI display name is preserved:
        self.assertEqual(tasks['for-loop-2'].task_info.name, 'My custom Loop')

        # 2. Downstream task references the stable DAG task key:
        consumer_producer_task = (
            tasks['collect']
            .inputs.parameters['items']
            .task_output_parameter.producer_task
        )
        self.assertEqual(consumer_producer_task, 'for-loop-2')

    def test_parallelfor_nested_legal_params2(self):

        @dsl.component
        def add_two_ints(num1: int, num2: int) -> int:
            return num1 + num2

        @dsl.component
        def add(nums: List[List[int]]) -> int:
            import itertools

            return sum(itertools.chain(*nums))

        @dsl.pipeline
        def my_pipeline():
            with dsl.ParallelFor([1, 2, 3]) as v1:
                with dsl.ParallelFor([1, 2, 3]) as v2:
                    t = add_two_ints(num1=v1, num2=v2)

                x = add(nums=dsl.Collected(t.output))

    def test_producer_and_consumer_in_same_context(self):

        with self.assertRaisesRegex(
            compiler_utils.InvalidTopologyException,
            r'dsl\.Collected can only be used to fan-in outputs produced by a task within a dsl\.ParallelFor context to a task outside of the dsl\.ParallelFor context\. Producer task double is either not in a dsl\.ParallelFor context or is only in a dsl\.ParallelFor that also contains consumer task add\.',
        ):

            @dsl.pipeline
            def math_pipeline():
                with dsl.ParallelFor([1, 2, 3]) as x:
                    t = double(num=x)
                    add(nums=dsl.Collected(t.output))

    def test_no_parallelfor_context(self):

        with self.assertRaisesRegex(
            compiler_utils.InvalidTopologyException,
            r'dsl\.Collected can only be used to fan-in outputs produced by a task within a dsl\.ParallelFor context to a task outside of the dsl\.ParallelFor context\. Producer task double is either not in a dsl\.ParallelFor context or is only in a dsl\.ParallelFor that also contains consumer task add\.',
        ):

            @dsl.pipeline
            def math_pipeline():
                t = double(num=1)
                add(nums=dsl.Collected(t.output))


class TestValidIgnoreUpstreamTaskSyntax(unittest.TestCase):
    def test_ignore_upstream_failure_with_unset_default_input(self):

        @dsl.component
        def comp(req: str, opt: str = 'default'):
            pass

        @dsl.pipeline
        def my_pipeline():
            comp(req='hello').ignore_upstream_failure()

        with tempfile.TemporaryDirectory() as tmpdir:
            compiler.Compiler().compile(
                pipeline_func=my_pipeline,
                package_path=os.path.join(tmpdir, 'pipeline.yaml'),
            )

    def test_ignore_upstream_failure_with_unset_optional_input(self):

        @dsl.component
        def comp(req: str, opt: Optional[str] = None):
            pass

        @dsl.pipeline
        def my_pipeline():
            comp(req='hello').ignore_upstream_failure()

        with tempfile.TemporaryDirectory() as tmpdir:
            compiler.Compiler().compile(
                pipeline_func=my_pipeline,
                package_path=os.path.join(tmpdir, 'pipeline.yaml'),
            )

    def test_basic_permitted(self):

        @dsl.component
        def fail_op(message: str) -> str:
            import sys

            print(message)
            sys.exit(1)
            return message

        @dsl.component
        def print_op(message: str = 'default'):
            print(message)

        @dsl.pipeline()
        def my_pipeline(sample_input1: str = 'message'):
            task = fail_op(message=sample_input1)
            clean_up_task = print_op(
                message=task.output
            ).ignore_upstream_failure()

        self.assertEqual(
            my_pipeline.pipeline_spec.root.dag.tasks[
                'print-op'
            ].trigger_policy.strategy,
            2,
        )
        self.assertEqual(
            my_pipeline.pipeline_spec.root.dag.tasks[
                'fail-op'
            ].trigger_policy.strategy,
            0,
        )

    def test_can_use_task_final_status(self):

        @dsl.component
        def worker_component() -> str:
            return 'hello'

        @dsl.component
        def cancel_handler(
            status: PipelineTaskFinalStatus,
            text: str = '',
        ):
            print(text)
            print(status)

        @dsl.pipeline
        def my_pipeline():
            worker_task = worker_component()
            exit_task = cancel_handler(
                text=worker_task.output
            ).ignore_upstream_failure()

        self.assertEqual(
            my_pipeline.pipeline_spec.root.dag.tasks[
                'cancel-handler'
            ].trigger_policy.strategy,
            2,
        )
        self.assertEqual(
            my_pipeline.pipeline_spec.root.dag.tasks['cancel-handler']
            .inputs.parameters['status']
            .task_final_status.producer_task,
            'worker-component',
        )

        status_param = my_pipeline.pipeline_spec.components[
            'comp-cancel-handler'
        ].input_definitions.parameters['status']
        self.assertTrue(status_param.is_optional)
        self.assertEqual(
            status_param.parameter_type, type_utils.TASK_FINAL_STATUS
        )

        self.assertEqual(
            my_pipeline.pipeline_spec.root.dag.tasks[
                'worker-component'
            ].trigger_policy.strategy,
            0,
        )

    def test_cannot_use_task_final_status_under_task_group(self):

        @dsl.component
        def worker_component() -> str:
            return 'hello'

        @dsl.component
        def cancel_handler(
            status: PipelineTaskFinalStatus,
            text: str = '',
        ):
            print(text)
            print(status)

        with self.assertRaisesRegex(
            compiler_utils.InvalidTopologyException,
            r"Tasks that use '\.ignore_upstream_failure\(\)' and 'PipelineTaskFinalStatus' must have exactly one dependent upstream task within the same control flow scope\. Got task 'cancel-handler' beneath a 'dsl\.Condition' that does not also contain the upstream dependent task\.",
        ):

            @dsl.pipeline
            def my_pipeline():
                worker_task = worker_component()
                with dsl.Condition(worker_task.output == 'foo'):
                    exit_task = cancel_handler(
                        text=worker_task.output
                    ).ignore_upstream_failure()

    def test_cannot_use_final_task_status_if_zero_dependencies(self):

        @dsl.component
        def worker_component() -> str:
            return 'hello'

        @dsl.component
        def cancel_handler(
            status: PipelineTaskFinalStatus,
        ):
            print(status)

        with self.assertRaisesRegex(
            compiler_utils.InvalidTopologyException,
            r"Tasks that use '\.ignore_upstream_failure\(\)' and 'PipelineTaskFinalStatus' must have exactly one dependent upstream task\. Got task 'cancel-handler with no upstream dependencies\.",
        ):

            @dsl.pipeline
            def my_pipeline():
                worker_task = worker_component()
                exit_task = cancel_handler().ignore_upstream_failure()

    def test_cannot_use_task_final_status_if_more_than_one_dependency_implicit(
        self,
    ):

        @dsl.component
        def worker_component() -> str:
            return 'hello'

        @dsl.component
        def cancel_handler(
            status: PipelineTaskFinalStatus,
            a: str = '',
            b: str = '',
        ):
            print(status)

        with self.assertRaisesRegex(
            compiler_utils.InvalidTopologyException,
            r"Tasks that use '\.ignore_upstream_failure\(\)' and 'PipelineTaskFinalStatus' must have exactly one dependent upstream task\. Got 2 dependent tasks: \['worker-component', 'worker-component-2']\.",
        ):

            @dsl.pipeline
            def my_pipeline():
                worker_task1 = worker_component()
                worker_task2 = worker_component()
                exit_task = cancel_handler(
                    a=worker_task1.output, b=worker_task2.output
                ).ignore_upstream_failure()

    def test_cannot_use_task_final_status_if_more_than_one_dependency_explicit(
        self,
    ):

        @dsl.component
        def worker_component() -> str:
            return 'hello'

        @dsl.component
        def cancel_handler(
            status: PipelineTaskFinalStatus,
        ):
            print(status)

        with self.assertRaisesRegex(
            compiler_utils.InvalidTopologyException,
            r"Tasks that use '\.ignore_upstream_failure\(\)' and 'PipelineTaskFinalStatus' must have exactly one dependent upstream task\. Got 2 dependent tasks: \['worker-component', 'worker-component-2']\.",
        ):

            @dsl.pipeline
            def my_pipeline():
                worker_task1 = worker_component()
                worker_task2 = worker_component()
                exit_task = (
                    cancel_handler()
                    .after(worker_task1, worker_task2)
                    .ignore_upstream_failure()
                )

    def test_component_with_no_input_permitted(self):

        @dsl.component
        def fail_op(message: str) -> str:
            import sys

            print(message)
            sys.exit(1)
            return message

        @dsl.component
        def print_op():
            print('default')

        @dsl.pipeline()
        def my_pipeline(sample_input1: str = 'message'):
            task = fail_op(message=sample_input1)
            clean_up_task = print_op().ignore_upstream_failure()

        self.assertEqual(
            my_pipeline.pipeline_spec.root.dag.tasks[
                'print-op'
            ].trigger_policy.strategy,
            2,
        )
        self.assertEqual(
            my_pipeline.pipeline_spec.root.dag.tasks[
                'fail-op'
            ].trigger_policy.strategy,
            0,
        )

    def test_clean_up_on_wrapped_pipeline_permitted(self):

        @dsl.component
        def fail_op(message: str = 'message') -> str:
            import sys

            print(message)
            sys.exit(1)
            return message

        @dsl.component
        def print_op(message: str = 'message'):
            print(message)

        @dsl.pipeline
        def wrapped_pipeline(message: str = 'message') -> str:
            task = fail_op(message=message)
            return task.output

        @dsl.pipeline
        def my_pipeline(sample_input1: str = 'message'):
            task = wrapped_pipeline(message=sample_input1)
            clean_up_task = print_op(
                message=task.output
            ).ignore_upstream_failure()

        self.assertEqual(
            my_pipeline.pipeline_spec.root.dag.tasks[
                'print-op'
            ].trigger_policy.strategy,
            2,
        )
        self.assertEqual(
            my_pipeline.pipeline_spec.root.dag.tasks[
                'wrapped-pipeline'
            ].trigger_policy.strategy,
            0,
        )

    def test_ignore_upstream_on_pipeline_task(self):

        @dsl.component
        def fail_op(message: str = 'message') -> str:
            import sys

            print(message)
            sys.exit(1)
            return message

        @dsl.pipeline
        def wrapped_pipeline(message: str = 'message') -> str:
            task = print_and_return(text=message)
            return task.output

        @dsl.pipeline
        def my_pipeline(sample_input1: str = 'message'):
            task = fail_op(message=sample_input1)
            clean_up_task = wrapped_pipeline(
                message=task.output
            ).ignore_upstream_failure()

        self.assertEqual(
            my_pipeline.pipeline_spec.root.dag.tasks[
                'wrapped-pipeline'
            ].trigger_policy.strategy,
            2,
        )
        self.assertEqual(
            my_pipeline.pipeline_spec.root.dag.tasks[
                'fail-op'
            ].trigger_policy.strategy,
            0,
        )

    def test_clean_up_task_with_no_default_value_for_upstream_input_blocked(
        self,
    ):

        @dsl.component
        def fail_op(message: str) -> str:
            import sys

            print(message)
            sys.exit(1)
            return message

        with self.assertRaisesRegex(
            ValueError, r'Tasks can only use .ignore_upstream_failure()'
        ):

            @dsl.pipeline()
            def my_pipeline(sample_input1: str = 'message'):
                task = fail_op(message=sample_input1)
                clean_up_task = print_op(
                    message=task.output
                ).ignore_upstream_failure()

    def test_clean_up_task_with_no_default_value_for_pipeline_input_permitted(
        self,
    ):

        @dsl.component
        def fail_op(message: str) -> str:
            import sys

            print(message)
            sys.exit(1)
            return message

        @dsl.pipeline()
        def my_pipeline(sample_input1: str = 'message'):
            task = fail_op(message=sample_input1)
            clean_up_task = print_op(
                message=sample_input1
            ).ignore_upstream_failure()

        self.assertEqual(
            my_pipeline.pipeline_spec.root.dag.tasks[
                'print-op'
            ].trigger_policy.strategy,
            2,
        )
        self.assertEqual(
            my_pipeline.pipeline_spec.root.dag.tasks[
                'fail-op'
            ].trigger_policy.strategy,
            0,
        )

    def test_clean_up_task_with_no_default_value_for_constant_permitted(self):

        @dsl.component
        def fail_op(message: str) -> str:
            import sys

            print(message)
            sys.exit(1)
            return message

        @dsl.pipeline()
        def my_pipeline(sample_input1: str = 'message'):
            task = fail_op(message=sample_input1)
            clean_up_task = print_op(message='sample').ignore_upstream_failure()

        self.assertEqual(
            my_pipeline.pipeline_spec.root.dag.tasks[
                'print-op'
            ].trigger_policy.strategy,
            2,
        )
        self.assertEqual(
            my_pipeline.pipeline_spec.root.dag.tasks[
                'fail-op'
            ].trigger_policy.strategy,
            0,
        )

    def test_clean_up_task_with_required_static_list_of_upstream_outputs_blocked(
        self,
    ):

        @dsl.component
        def make() -> str:
            return 'x'

        @dsl.component
        def train(model: Output[Model]):
            pass

        @dsl.component
        def collect(xs: list):
            pass

        @dsl.component
        def consume(models: Input[List[Model]]):
            pass

        with self.assertRaisesRegex(
            ValueError,
            r"Input 'xs' of task 'collect' is a list that contains an output "
            r"of upstream task 'make', but 'xs' has no default value\.",
        ):

            @dsl.pipeline
            def parameter_list_pipeline():
                collect(xs=[make().output, 1]).ignore_upstream_failure()

        with self.assertRaisesRegex(
            ValueError,
            r"Input 'models' of task 'consume' is a list that contains an "
            r"output of upstream task 'train', but 'models' has no default "
            r'value\.',
        ):

            @dsl.pipeline
            def artifact_list_pipeline():
                consume(
                    models=[train().outputs['model']]
                ).ignore_upstream_failure()

    def test_clean_up_task_with_optional_or_parent_input_static_list_permitted(
        self,
    ):

        @dsl.component
        def make() -> str:
            return 'x'

        @dsl.component
        def train(model: Output[Model]):
            pass

        @dsl.component
        def collect(xs: list):
            pass

        @dsl.component
        def collect_or_default(xs: list = []):
            pass

        @dsl.component
        def consume(models: Optional[Input[List[Model]]] = None):
            pass

        @dsl.component
        def consume_required(models: Input[List[Model]]):
            pass

        @dsl.pipeline
        def nested(a: str, b: str, m: Input[Model]):
            collect(xs=[a, b, 'c']).ignore_upstream_failure()
            consume_required(models=[m, m]).ignore_upstream_failure()

        @dsl.pipeline
        def my_pipeline(a: str = 'a', b: str = 'b'):
            collect_or_default(xs=[make().output, a]).ignore_upstream_failure()
            consume(models=[train().outputs['model']]).ignore_upstream_failure()
            nested(a=a, b=b, m=train().outputs['model'])

        tasks = my_pipeline.pipeline_spec.root.dag.tasks
        for task_name in ['collect-or-default', 'consume']:
            self.assertEqual(tasks[task_name].trigger_policy.strategy, 2)

    def test_clean_up_task_with_loop_item_in_required_list_permitted(self):

        @dsl.component
        def vals() -> List[str]:
            return ['a']

        @dsl.component
        def records() -> List[dict]:
            return [{'label': 'a'}]

        @dsl.component
        def train(model: Output[Model]):
            pass

        @dsl.component
        def fail_op():
            pass

        @dsl.component
        def clean_up_list(xs: List[str]):
            pass

        @dsl.component
        def clean_up_untyped_list(xs: list):
            pass

        @dsl.component
        def describe_list(models: Input[List[Model]]):
            pass

        @dsl.pipeline
        def train_all() -> List[Model]:
            with dsl.ParallelFor(['a', 'b']):
                trained = train()
            return dsl.Collected(trained.outputs['model'])

        # A loop item carries the name of the task that produced the items,
        # but an iteration has its item even when an upstream task fails.
        def loop_item_list():
            with dsl.ParallelFor(vals().output) as value:
                clean_up_list(xs=[value, 'b']).after(
                    fail_op()
                ).ignore_upstream_failure()

        def loop_item_field_list():
            with dsl.ParallelFor(records().output) as record:
                clean_up_untyped_list(xs=[record.label]).after(
                    fail_op()
                ).ignore_upstream_failure()

        def loop_artifact_list():
            with dsl.ParallelFor(train_all().output) as model:
                describe_list(models=[model]).after(
                    fail_op()
                ).ignore_upstream_failure()

        for body, task_name in [
            (loop_item_list, 'clean-up-list'),
            (loop_item_field_list, 'clean-up-untyped-list'),
            (loop_artifact_list, 'describe-list'),
        ]:
            with self.subTest(body.__name__):
                pipeline = dsl.pipeline(name=body.__name__.replace('_', '-'))(
                    body
                )
                tasks = {
                    name: task
                    for component in pipeline.pipeline_spec.components.values()
                    for name, task in component.dag.tasks.items()
                }
                self.assertEqual(tasks[task_name].trigger_policy.strategy, 2)

    def test_clean_up_task_with_upstream_output_inside_loop_blocked(self):

        @dsl.component
        def vals() -> List[str]:
            return ['a']

        @dsl.component
        def make() -> str:
            return 'x'

        @dsl.component
        def clean_up(x: str):
            pass

        @dsl.component
        def clean_up_list(xs: List[str]):
            pass

        with self.assertRaisesRegex(
            ValueError,
            r"argument is an output of an upstream task 'make', but 'x' has "
            r'no default value\.',
        ):

            @dsl.pipeline
            def scalar_pipeline():
                with dsl.ParallelFor(vals().output):
                    clean_up(x=make().output).ignore_upstream_failure()

        with self.assertRaisesRegex(
            ValueError,
            r"Input 'xs' of task 'clean-up-list' is a list that contains an "
            r"output of upstream task 'make', but 'xs' has no default value\.",
        ):

            @dsl.pipeline
            def list_pipeline():
                with dsl.ParallelFor(vals().output) as value:
                    clean_up_list(
                        xs=[value, make().output]
                    ).ignore_upstream_failure()


class TestOutputDefinitionsPresentWhenCompilingComponents(unittest.TestCase):
    def test_basic_permitted(self):

        @dsl.component
        def comp(message: str) -> str:
            return message

        self.assertIn(
            'Output', comp.pipeline_spec.root.output_definitions.parameters
        )


class TestFanInTaskOutputs(unittest.TestCase):
    def test_parameter_outputs_compile_as_ordered_list(self):

        @dsl.component
        def produce(value: str) -> str:
            return value

        @dsl.component
        def consume(values: List[str]):
            print(values)

        @dsl.pipeline
        def my_pipeline():
            first = produce(value='first')
            second = produce(value='second')
            consume(values=[first.output, second.output, first.output])

        parameter_list = (
            my_pipeline.pipeline_spec.root.dag.tasks['consume']
            .inputs.parameters['values']
            .parameter_list
        )
        self.assertEqual(
            [
                (
                    item.task_output_parameter.producer_task,
                    item.task_output_parameter.output_parameter_key,
                )
                for item in parameter_list.items
            ],
            [
                ('produce', 'Output'),
                ('produce-2', 'Output'),
                ('produce', 'Output'),
            ],
        )

    def test_single_parameter_output_compiles_as_list(self):

        @dsl.component
        def produce() -> str:
            return 'value'

        @dsl.component
        def consume(values: List[str]):
            print(values)

        @dsl.pipeline
        def my_pipeline():
            consume(values=[produce().output])

        items = (
            my_pipeline.pipeline_spec.root.dag.tasks['consume']
            .inputs.parameters['values']
            .parameter_list.items
        )
        self.assertEqual(len(items), 1)
        self.assertEqual(
            items[0].task_output_parameter.producer_task, 'produce'
        )

    def test_artifact_outputs_compile_as_ordered_list(self):

        @dsl.component
        def train_svc() -> Model:
            return Model(uri='svc')

        @dsl.component
        def train_xgb() -> Model:
            return Model(uri='xgb')

        @dsl.component
        def train_lr() -> Model:
            return Model(uri='lr')

        @dsl.component
        def evaluate_models(models: Input[List[Model]]):
            print(models)

        @dsl.pipeline
        def my_pipeline():
            svc = train_svc()
            xgb = train_xgb()
            lr = train_lr()
            models = [svc.output, xgb.output, lr.output]
            evaluate_models(models=models)

        artifact_list = (
            my_pipeline.pipeline_spec.root.dag.tasks['evaluate-models']
            .inputs.artifacts['models']
            .artifact_list
        )
        self.assertEqual(
            [
                (
                    item.task_output_artifact.producer_task,
                    item.task_output_artifact.output_artifact_key,
                )
                for item in artifact_list.items
            ],
            [
                ('train-svc', 'Output'),
                ('train-xgb', 'Output'),
                ('train-lr', 'Output'),
            ],
        )

    def test_heterogeneous_artifact_list_reports_mismatched_type(self):

        @dsl.component
        def produce_model() -> Model:
            return Model(uri='model')

        @dsl.component
        def produce_dataset() -> Dataset:
            return Dataset(uri='dataset')

        @dsl.component
        def consume(models: Input[List[Model]]):
            print(models)

        with self.assertRaisesRegex(
            type_utils.InconsistentTypeException,
            r"Argument type 'system\.Dataset@0\.0\.1'.*'system\.Model@0\.0\.1'",
        ):

            @dsl.pipeline
            def my_pipeline():
                model = produce_model()
                dataset = produce_dataset()
                consume(models=[model.output, dataset.output])

    def test_channel_list_crosses_dag_boundary(self):

        @dsl.component
        def produce(value: str) -> str:
            return value

        @dsl.component
        def consume(values: List[str]):
            print(values)

        @dsl.pipeline
        def my_pipeline(run_consumer: bool = True):
            first = produce(value='first')
            second = produce(value='second')
            with dsl.If(run_consumer == True):
                consume(values=[first.output, second.output])

        condition_component = my_pipeline.pipeline_spec.components[
            'comp-condition-1'
        ]
        parameter_list = (
            condition_component.dag.tasks['consume']
            .inputs.parameters['values']
            .parameter_list
        )
        self.assertEqual(
            [item.component_input_parameter for item in parameter_list.items],
            [
                'pipelinechannel--produce-Output',
                'pipelinechannel--produce-2-Output',
            ],
        )

    def test_loop_item_subvariables_compile_with_selectors(self):

        @dsl.component
        def consume(values: list):
            print(values)

        @dsl.pipeline
        def my_pipeline():
            with dsl.ParallelFor([{'first': 'a', 'second': 'b'}]) as item:
                consume(values=[item.first, item.second])

        loop_component = next(
            component
            for name, component in my_pipeline.pipeline_spec.components.items()
            if name.startswith('comp-for-loop-')
        )
        items = (
            loop_component.dag.tasks['consume']
            .inputs.parameters['values']
            .parameter_list.items
        )
        self.assertEqual(
            [item.parameter_expression_selector for item in items],
            [
                'parseJson(string_value)["first"]',
                'parseJson(string_value)["second"]',
            ],
        )

    def test_loop_items_of_unknown_type_keep_placeholder_lowering(self):

        @dsl.component
        def produce_untyped() -> list:
            return [1]

        @dsl.component
        def consume(values: List[int]):
            print(values)

        @dsl.component
        def consume_untyped(values: list):
            print(values)

        def untyped_items():
            with dsl.ParallelFor(produce_untyped().output) as item:
                consume(values=[item])

        def constant_record_fields():
            with dsl.ParallelFor([{'a': 1, 'b': 'x'}]) as record:
                consume(values=[record.b])

        def none_item():
            with dsl.ParallelFor([1, 2]) as item:
                consume_untyped(values=[item, None])

        # The item type of a raw list comes from its first element, so a
        # later item may be a list.
        def mixed_raw_items():
            with dsl.ParallelFor([1, [2]]) as item:
                consume(values=[item])

        # The type of a raw record's field comes from its first field.
        def raw_record_list_field():
            with dsl.ParallelFor([{'label': 'ok', 'nums': [1]}]) as record:
                consume_untyped(values=[record.nums])

        def consumer_input(
            pipeline: graph_component.GraphComponent,
        ) -> pipeline_spec_pb2.TaskInputsSpec.InputParameterSpec:
            loop_component = next(
                component
                for name, component in pipeline.pipeline_spec.components.items()
                if name.startswith('comp-for-loop-')
            )
            task = next(
                task
                for name, task in loop_component.dag.tasks.items()
                if name.startswith('consume')
            )
            return task.inputs.parameters['values']

        for body in [
            untyped_items,
            constant_record_fields,
            none_item,
            mixed_raw_items,
            raw_record_list_field,
        ]:
            with (
                self.subTest(body.__name__),
                self.assertWarnsRegex(
                    UserWarning, 'compiled as a constant with pipeline channel'
                ),
            ):
                pipeline = dsl.pipeline(name=body.__name__.replace('_', '-'))(
                    body
                )
                self.assertEqual(
                    consumer_input(pipeline).WhichOneof('kind'), 'runtime_value'
                )

        @dsl.pipeline
        def typed_items():
            with dsl.ParallelFor([1, 2]) as item:
                consume(values=[item, 3])

        @dsl.component
        def produce_strings() -> list[str]:
            return ['a']

        @dsl.component
        def produce_records() -> List[Dict[str, int]]:
            return [{'score': 1}]

        @dsl.component
        def consume_strings(values: List[str]):
            print(values)

        @dsl.pipeline
        def builtin_typed_items():
            with dsl.ParallelFor(produce_strings().output) as item:
                consume_strings(values=[item])

        @dsl.pipeline
        def declared_record_field():
            with dsl.ParallelFor(produce_records().output) as record:
                consume(values=[record.score])

        @dsl.pipeline
        def raw_record_scalar_field():
            with dsl.ParallelFor([{'label': 'ok', 'nums': [1]}]) as record:
                consume_untyped(values=[record.label])

        for pipeline in [
            typed_items,
            builtin_typed_items,
            declared_record_field,
            raw_record_scalar_field,
        ]:
            with self.subTest(pipeline=pipeline.name):
                self.assertEqual(
                    consumer_input(pipeline).WhichOneof('kind'),
                    'parameter_list',
                )

        # An item of an untyped list may hold a list, which a static list
        # can't contain, so it keeps placeholder lowering for an untyped
        # destination too.
        def untyped_destination():
            with dsl.ParallelFor(produce_untyped().output) as item:
                consume_untyped(values=[item])

        with self.assertWarnsRegex(
            UserWarning, 'compiled as a constant with pipeline channel'
        ):
            pipeline = dsl.pipeline(name='untyped-destination')(
                untyped_destination
            )
        self.assertEqual(
            consumer_input(pipeline).WhichOneof('kind'), 'runtime_value'
        )

    def test_constant_list_compilation_is_unchanged(self):

        @dsl.component
        def consume(values: List[str]):
            print(values)

        @dsl.pipeline
        def my_pipeline():
            consume(values=['first', 'second'])

        parameter_input = my_pipeline.pipeline_spec.root.dag.tasks[
            'consume'
        ].inputs.parameters['values']
        self.assertEqual(parameter_input.WhichOneof('kind'), 'runtime_value')
        self.assertEqual(
            [
                value.string_value
                for value in parameter_input.runtime_value.constant.list_value.values
            ],
            ['first', 'second'],
        )

    def test_constant_items_compile_in_authored_order(self):

        @dsl.component
        def produce() -> str:
            return 'value'

        @dsl.component
        def consume(values: list):
            print(values)

        @dsl.pipeline
        def my_pipeline():
            consume(values=['first', produce().output, 2, ['nested', 1]])

        items = (
            my_pipeline.pipeline_spec.root.dag.tasks['consume']
            .inputs.parameters['values']
            .parameter_list.items
        )
        self.assertEqual(
            [item.WhichOneof('kind') for item in items],
            ['constant', 'task_output_parameter', 'constant', 'constant'],
        )
        self.assertEqual(items[0].constant.string_value, 'first')
        self.assertEqual(items[2].constant.number_value, 2)
        self.assertEqual(
            [
                value.string_value or value.number_value
                for value in items[3].constant.list_value.values
            ],
            ['nested', 1],
        )

    def test_typed_constants_are_not_checked_against_element_type(self):

        @dsl.component
        def produce() -> float:
            return 0.1

        @dsl.component
        def consume(candidates: List[float]):
            print(candidates)

        @dsl.pipeline
        def my_pipeline():
            consume(candidates=[produce().output, 'baseline'])

        items = (
            my_pipeline.pipeline_spec.root.dag.tasks['consume']
            .inputs.parameters['candidates']
            .parameter_list.items
        )
        self.assertEqual(items[1].constant.string_value, 'baseline')

    def test_untyped_list_accepts_mixed_scalar_parameter_types(self):

        @dsl.component
        def produce_string() -> str:
            return 'value'

        @dsl.component
        def produce_integer() -> int:
            return 1

        @dsl.component
        def consume(values: List):
            print(values)

        with warnings.catch_warnings():
            warnings.simplefilter('error', UserWarning)

            @dsl.pipeline
            def my_pipeline():
                consume(
                    values=[
                        produce_string().output,
                        produce_integer().output,
                    ]
                )

        items = (
            my_pipeline.pipeline_spec.root.dag.tasks['consume']
            .inputs.parameters['values']
            .parameter_list.items
        )
        self.assertEqual(len(items), 2)

    def test_non_static_channel_lists_keep_placeholder_lowering(self):

        @dsl.component
        def produce_string() -> str:
            return 'value'

        @dsl.component
        def produce_integer() -> int:
            return 1

        @dsl.component
        def produce_list() -> List[str]:
            return ['value']

        @dsl.component
        def produce_model() -> Model:
            return Model(uri='gs://model')

        @dsl.component
        def consume(values: List[str]):
            print(values)

        @dsl.component
        def consume_untyped(values: list):
            print(values)

        @dsl.component
        def consume_any(values: List[Any]):
            print(values)

        @dsl.component
        def consume_optional(values: List[Optional[str]]):
            print(values)

        @dsl.component
        def consume_literal(values: List[Literal['a', 'b']]):
            print(values)

        cases = {
            'embedded in string': lambda: consume(
                values=[f'{produce_string().output}-x']
            ),
            'Any element type': lambda: consume_any(
                values=[produce_string().output, 'b']
            ),
            'Optional element type': lambda: consume_optional(
                values=[produce_string().output]
            ),
            'Literal element type with embedded channel': lambda: (
                consume_literal(values=[f'{produce_string().output}-x'])
            ),
            'list-valued channel': lambda: consume(
                values=[produce_list().output]
            ),
            'incompatible element type': lambda: consume(
                values=[produce_integer().output]
            ),
            'artifact channel': lambda: consume_untyped(
                values=[produce_model().output]
            ),
            'collected channel': None,
        }
        for name, build in cases.items():
            with (
                self.subTest(name),
                self.assertWarnsRegex(
                    UserWarning, 'compiled as a constant with pipeline channel'
                ),
            ):
                if build is None:

                    @dsl.pipeline
                    def my_pipeline():
                        with dsl.ParallelFor(['a', 'b']):
                            produced = produce_string()
                        consume_untyped(values=[dsl.Collected(produced.output)])
                else:

                    @dsl.pipeline
                    def my_pipeline():
                        build()

                consumer = next(
                    task
                    for task_name, task in my_pipeline.pipeline_spec.root.dag.tasks.items()
                    if task_name.startswith('consume')
                )
                values = consumer.inputs.parameters['values']
                self.assertEqual(values.WhichOneof('kind'), 'runtime_value')
                self.assertIn(
                    "{{$.inputs.parameters['pipelinechannel--",
                    values.runtime_value.constant.list_value.values[
                        0
                    ].string_value,
                )

    def test_artifact_list_rejects_non_artifact_members(self):

        @dsl.component
        def produce_parameter() -> str:
            return 'value'

        @dsl.component
        def produce_artifact() -> Model:
            return Model(uri='gs://model')

        @dsl.component
        def consume(models: Input[List[Model]]):
            print(models)

        for name, member in {
            'parameter channel': lambda: produce_parameter().output,
            'constant': lambda: 'gs://model',
        }.items():
            with (
                self.subTest(name),
                self.assertRaisesRegex(
                    TypeError,
                    'Artifact list item 1 must be a scalar artifact channel',
                ),
            ):

                @dsl.pipeline
                def my_pipeline():
                    consume(models=[produce_artifact().output, member()])

    def test_oneof_channel_in_list_is_rejected(self):

        @dsl.component
        def produce(value: str) -> str:
            return value

        @dsl.component
        def consume(values: List[str]):
            print(values)

        with self.assertRaisesRegex(
            TypeError, 'List item 0 cannot be dsl.OneOf'
        ):

            @dsl.pipeline
            def my_pipeline(condition: bool = True):
                with dsl.If(condition == True):
                    first = produce(value='first')
                with dsl.Else():
                    second = produce(value='second')
                consume(values=[dsl.OneOf(first.output, second.output)])

    def test_list_valued_artifact_channel_is_rejected(self):

        @dsl.component
        def produce_one() -> Model:
            return Model(uri='gs://model')

        @dsl.pipeline
        def produce() -> List[Model]:
            with dsl.ParallelFor([1, 2]):
                model = produce_one()
            return dsl.Collected(model.output)

        @dsl.component
        def consume(models: Input[List[Model]]):
            print(models)

        with self.assertRaisesRegex(
            TypeError, 'Artifact list item 0 must be scalar'
        ):

            @dsl.pipeline
            def my_pipeline():
                consume(models=[produce().output])

    def test_channel_list_requires_list_typed_destination(self):

        @dsl.component
        def produce() -> str:
            return 'value'

        @dsl.component
        def consume(value: str):
            print(value)

        with self.assertRaisesRegex(
            type_utils.InconsistentTypeException, "Argument type 'LIST'"
        ):

            @dsl.pipeline
            def my_pipeline():
                consume(value=[produce().output])


class TestListOfArtifactsInterfaceCompileAndLoad(unittest.TestCase):
    def test_python_component(self):

        @dsl.component
        def python_component(input_list: Input[List[Artifact]]):
            pass

        self.assertEqual(
            python_component.pipeline_spec.root.input_definitions.artifacts[
                'input_list'
            ].is_artifact_list,
            True,
        )
        self.assertEqual(
            python_component.pipeline_spec.components['comp-python-component']
            .input_definitions.artifacts['input_list']
            .is_artifact_list,
            True,
        )

        with tempfile.TemporaryDirectory() as tempdir:
            output_yaml = os.path.join(tempdir, 'pipeline.yaml')
            compiler.Compiler().compile(
                pipeline_func=python_component, package_path=output_yaml
            )
            loaded_component = components.load_component_from_file(output_yaml)

        self.assertEqual(
            loaded_component.pipeline_spec.root.input_definitions.artifacts[
                'input_list'
            ].is_artifact_list,
            True,
        )
        self.assertEqual(
            loaded_component.pipeline_spec.components['comp-python-component']
            .input_definitions.artifacts['input_list']
            .is_artifact_list,
            True,
        )

    def test_container_component(self):

        @dsl.container_component
        def container_component(input_list: Input[List[Artifact]]):
            return dsl.ContainerSpec(
                image='alpine', command=['echo'], args=['hello world']
            )

        self.assertEqual(
            container_component.pipeline_spec.root.input_definitions.artifacts[
                'input_list'
            ].is_artifact_list,
            True,
        )
        self.assertEqual(
            container_component.pipeline_spec.components[
                'comp-container-component'
            ]
            .input_definitions.artifacts['input_list']
            .is_artifact_list,
            True,
        )

        with tempfile.TemporaryDirectory() as tempdir:
            output_yaml = os.path.join(tempdir, 'pipeline.yaml')
            compiler.Compiler().compile(
                pipeline_func=container_component, package_path=output_yaml
            )
            loaded_component = components.load_component_from_file(output_yaml)

        self.assertEqual(
            loaded_component.pipeline_spec.root.input_definitions.artifacts[
                'input_list'
            ].is_artifact_list,
            True,
        )
        self.assertEqual(
            loaded_component.pipeline_spec.components[
                'comp-container-component'
            ]
            .input_definitions.artifacts['input_list']
            .is_artifact_list,
            True,
        )

    def test_pipeline(self):

        @dsl.component
        def python_component(input_list: Input[List[Artifact]]):
            pass

        @dsl.pipeline
        def pipeline_component(input_list: Input[List[Artifact]]):
            python_component(input_list=input_list)

        self.assertEqual(
            pipeline_component.pipeline_spec.root.input_definitions.artifacts[
                'input_list'
            ].is_artifact_list,
            True,
        )
        self.assertEqual(
            pipeline_component.pipeline_spec.components['comp-python-component']
            .input_definitions.artifacts['input_list']
            .is_artifact_list,
            True,
        )

        with tempfile.TemporaryDirectory() as tempdir:
            output_yaml = os.path.join(tempdir, 'pipeline.yaml')
            compiler.Compiler().compile(
                pipeline_func=pipeline_component, package_path=output_yaml
            )
            loaded_component = components.load_component_from_file(output_yaml)

        self.assertEqual(
            loaded_component.pipeline_spec.root.input_definitions.artifacts[
                'input_list'
            ].is_artifact_list,
            True,
        )
        self.assertEqual(
            loaded_component.pipeline_spec.components['comp-python-component']
            .input_definitions.artifacts['input_list']
            .is_artifact_list,
            True,
        )


def foo_platform_set_bar_feature(
    task: pipeline_task.PipelineTask, val: str
) -> pipeline_task.PipelineTask:
    platform_key = 'platform_foo'
    feature_key = 'bar'

    platform_struct = task.platform_config.get(platform_key, {})
    platform_struct[feature_key] = val
    task.platform_config[platform_key] = platform_struct
    return task


def foo_platform_append_bop_feature(
    task: pipeline_task.PipelineTask, val: str
) -> pipeline_task.PipelineTask:
    platform_key = 'platform_foo'
    feature_key = 'bop'

    platform_struct = task.platform_config.get(platform_key, {})
    feature_list = platform_struct.get(feature_key, [])
    feature_list.append(val)
    platform_struct[feature_key] = feature_list
    task.platform_config[platform_key] = platform_struct
    return task


def baz_platform_set_bat_feature(
    task: pipeline_task.PipelineTask, val: str
) -> pipeline_task.PipelineTask:
    platform_key = 'platform_baz'
    feature_key = 'bat'

    platform_struct = task.platform_config.get(platform_key, {})
    platform_struct[feature_key] = val
    task.platform_config[platform_key] = platform_struct
    return task


def compile_and_reload(
    pipeline: graph_component.GraphComponent,
) -> yaml_component.YamlComponent:
    with tempfile.TemporaryDirectory() as tempdir:
        output_yaml = os.path.join(tempdir, 'pipeline.yaml')
        compiler.Compiler().compile(
            pipeline_func=pipeline, package_path=output_yaml
        )
        return components.load_component_from_file(output_yaml)


class TestResourceConfig(unittest.TestCase):
    def test_cpu_memory_optional(self):

        @dsl.pipeline
        def simple_pipeline():
            return_1()
            return_1().set_cpu_limit('5')
            return_1().set_memory_limit('50G')
            return_1().set_cpu_request('2').set_cpu_limit(
                '5'
            ).set_memory_request('4G').set_memory_limit('50G')

        dict_format = json_format.MessageToDict(simple_pipeline.pipeline_spec)

        self.assertNotIn(
            'resources',
            dict_format['deploymentSpec']['executors']['exec-return-1'][
                'container'
            ],
        )

        self.assertEqual(
            '5',
            dict_format['deploymentSpec']['executors']['exec-return-1-2'][
                'container'
            ]['resources']['resourceCpuLimit'],
        )
        self.assertEqual(
            5.0,
            dict_format['deploymentSpec']['executors']['exec-return-1-2'][
                'container'
            ]['resources']['cpuLimit'],
        )
        self.assertNotIn(
            'memoryLimit',
            dict_format['deploymentSpec']['executors']['exec-return-1-2'][
                'container'
            ]['resources'],
        )

        self.assertEqual(
            '50G',
            dict_format['deploymentSpec']['executors']['exec-return-1-3'][
                'container'
            ]['resources']['resourceMemoryLimit'],
        )
        self.assertEqual(
            50.0,
            dict_format['deploymentSpec']['executors']['exec-return-1-3'][
                'container'
            ]['resources']['memoryLimit'],
        )
        self.assertNotIn(
            'cpuLimit',
            dict_format['deploymentSpec']['executors']['exec-return-1-3'][
                'container'
            ]['resources'],
        )

        self.assertEqual(
            '2',
            dict_format['deploymentSpec']['executors']['exec-return-1-4'][
                'container'
            ]['resources']['resourceCpuRequest'],
        )
        self.assertEqual(
            2.0,
            dict_format['deploymentSpec']['executors']['exec-return-1-4'][
                'container'
            ]['resources']['cpuRequest'],
        )
        self.assertEqual(
            '5',
            dict_format['deploymentSpec']['executors']['exec-return-1-4'][
                'container'
            ]['resources']['resourceCpuLimit'],
        )
        self.assertEqual(
            5.0,
            dict_format['deploymentSpec']['executors']['exec-return-1-4'][
                'container'
            ]['resources']['cpuLimit'],
        )
        self.assertEqual(
            '4G',
            dict_format['deploymentSpec']['executors']['exec-return-1-4'][
                'container'
            ]['resources']['resourceMemoryRequest'],
        )
        self.assertEqual(
            4.0,
            dict_format['deploymentSpec']['executors']['exec-return-1-4'][
                'container'
            ]['resources']['memoryRequest'],
        )
        self.assertEqual(
            '50G',
            dict_format['deploymentSpec']['executors']['exec-return-1-4'][
                'container'
            ]['resources']['resourceMemoryLimit'],
        )
        self.assertEqual(
            50.0,
            dict_format['deploymentSpec']['executors']['exec-return-1-4'][
                'container'
            ]['resources']['memoryLimit'],
        )

    def test_cpu_memory_input_parameter(self):

        @dsl.pipeline
        def simple_pipeline(
            cpu_request: str,
            cpu_limt: str,
            memory_request: str,
            memory_limit: str,
            ac_type: str,
            ac_count: int,
        ):
            return_1().set_cpu_request(cpu_request).set_cpu_limit(
                cpu_limt
            ).set_memory_request(memory_request).set_memory_limit(
                memory_limit
            ).set_accelerator_limit(ac_count).set_accelerator_type(ac_type)

        dict_format = json_format.MessageToDict(simple_pipeline.pipeline_spec)
        resources = dict_format['deploymentSpec']['executors']['exec-return-1'][
            'container'
        ]['resources']

        self.assertIn('resourceCpuRequest', resources)
        self.assertNotIn('cpuRequest', resources)
        self.assertIn('resourceCpuLimit', resources)
        self.assertNotIn('cpuLimit', resources)
        self.assertIn('resourceMemoryRequest', resources)
        self.assertNotIn('memoryRequest', resources)
        self.assertIn('resourceMemoryLimit', resources)
        self.assertNotIn('memoryLimit', resources)
        self.assertIn('resourceType', resources['accelerator'])
        self.assertNotIn('type', resources['accelerator'])
        self.assertIn('resourceCount', resources['accelerator'])
        self.assertNotIn('count', resources['accelerator'])


class TestPlatformConfig(unittest.TestCase):
    def test_no_platform_config(self):

        @dsl.pipeline
        def my_pipeline():
            task = comp()

        expected = pipeline_spec_pb2.PlatformSpec()
        self.assertEqual(my_pipeline.platform_spec, expected)

        with tempfile.TemporaryDirectory() as tempdir:
            output_yaml = os.path.join(tempdir, 'pipeline.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_pipeline, package_path=output_yaml
            )
            loaded_comp = components.load_component_from_file(output_yaml)

            with open(output_yaml) as f:
                raw_docs = list(yaml.safe_load_all(f))

        self.assertEqual(loaded_comp.platform_spec, expected)
        # also check that it doesn't write an empty second document
        self.assertEqual(len(raw_docs), 1)

    def test_one_task_one_platform(self):

        @dsl.pipeline
        def my_pipeline():
            task = comp()
            foo_platform_set_bar_feature(task, 12)

        expected = pipeline_spec_pb2.PlatformSpec()
        json_format.ParseDict(
            {
                'platforms': {
                    'platform_foo': {
                        'deployment_spec': {
                            'executors': {'exec-comp': {'bar': 12}}
                        }
                    }
                }
            },
            expected,
        )
        self.assertEqual(my_pipeline.platform_spec, expected)

        loaded_pipeline = compile_and_reload(my_pipeline)

        self.assertEqual(loaded_pipeline.platform_spec, expected)

        # test that it can be compiled _again_ after reloading (tests YamlComponent internals)
        compile_and_reload(loaded_pipeline)

    def test_many_tasks_multiple_platforms(self):

        @dsl.pipeline
        def my_pipeline():
            task = comp()
            foo_platform_set_bar_feature(task, 12)
            foo_platform_append_bop_feature(task, 'element')
            baz_platform_set_bat_feature(task, 'hello')

        expected = pipeline_spec_pb2.PlatformSpec()
        json_format.ParseDict(
            {
                'platforms': {
                    'platform_foo': {
                        'deployment_spec': {
                            'executors': {
                                'exec-comp': {'bar': 12, 'bop': ['element']}
                            }
                        }
                    },
                    'platform_baz': {
                        'deployment_spec': {
                            'executors': {'exec-comp': {'bat': 'hello'}}
                        }
                    },
                }
            },
            expected,
        )
        self.assertEqual(my_pipeline.platform_spec, expected)

        loaded_pipeline = compile_and_reload(my_pipeline)

        self.assertEqual(loaded_pipeline.platform_spec, expected)

        # test that it can be compiled _again_ after reloading (tests YamlComponent internals)
        compile_and_reload(loaded_pipeline)

    def test_many_tasks_many_platforms(self):

        @dsl.pipeline
        def my_pipeline():
            task1 = comp()
            foo_platform_set_bar_feature(task1, 12)
            foo_platform_append_bop_feature(task1, 'a')
            baz_platform_set_bat_feature(task1, 'hello')
            task2 = comp()
            foo_platform_set_bar_feature(task2, 20)
            foo_platform_append_bop_feature(task2, 'b')
            foo_platform_append_bop_feature(task2, 'c')

        expected = pipeline_spec_pb2.PlatformSpec()
        json_format.ParseDict(
            {
                'platforms': {
                    'platform_foo': {
                        'deployment_spec': {
                            'executors': {
                                'exec-comp': {'bar': 12, 'bop': ['a']},
                                'exec-comp-2': {'bar': 20, 'bop': ['b', 'c']},
                            }
                        }
                    },
                    'platform_baz': {
                        'deployment_spec': {
                            'executors': {'exec-comp': {'bat': 'hello'}}
                        }
                    },
                }
            },
            expected,
        )

        self.assertEqual(my_pipeline.platform_spec, expected)

        loaded_pipeline = compile_and_reload(my_pipeline)

        self.assertEqual(loaded_pipeline.platform_spec, expected)

        # test that it can be compiled _again_ after reloading (tests YamlComponent internals)
        compile_and_reload(loaded_pipeline)

    def test_multiple_pipelines_with_inner_tasks(self):

        @dsl.pipeline
        def pipeline1():
            task1 = comp()
            foo_platform_set_bar_feature(task1, 12)
            foo_platform_append_bop_feature(task1, 'a')
            baz_platform_set_bat_feature(task1, 'hello')

        pipeline1_platform_spec = pipeline_spec_pb2.PlatformSpec()
        pipeline1_platform_spec.CopyFrom(pipeline1.platform_spec)

        @dsl.pipeline
        def pipeline2():
            task2 = comp()
            foo_platform_set_bar_feature(task2, 20)
            foo_platform_append_bop_feature(task2, 'b')
            foo_platform_append_bop_feature(task2, 'c')

        pipeline2_platform_spec = pipeline_spec_pb2.PlatformSpec()
        pipeline2_platform_spec.CopyFrom(pipeline2.platform_spec)

        @dsl.pipeline
        def my_pipeline():
            pipeline1()
            pipeline2()
            task3 = comp()
            foo_platform_set_bar_feature(task3, 20)
            foo_platform_append_bop_feature(task3, 'd')
            foo_platform_append_bop_feature(task3, 'e')

        expected = pipeline_spec_pb2.PlatformSpec()
        json_format.ParseDict(
            {
                'platforms': {
                    'platform_foo': {
                        'deployment_spec': {
                            'executors': {
                                'exec-comp': {'bar': 12, 'bop': ['a']},
                                'exec-comp-2': {'bar': 20, 'bop': ['b', 'c']},
                                'exec-comp-3': {'bar': 20, 'bop': ['d', 'e']},
                            }
                        }
                    },
                    'platform_baz': {
                        'deployment_spec': {
                            'executors': {'exec-comp': {'bat': 'hello'}}
                        }
                    },
                }
            },
            expected,
        )

        self.assertEqual(my_pipeline.platform_spec, expected)

        loaded_pipeline = compile_and_reload(my_pipeline)
        self.assertEqual(loaded_pipeline.platform_spec, expected)

        # pipeline1 and pipeline2 platform specs should be unchanged
        self.assertEqual(pipeline1_platform_spec, pipeline1.platform_spec)
        self.assertEqual(pipeline2_platform_spec, pipeline2.platform_spec)

        # test that it can be compiled _again_ after reloading (tests YamlComponent internals)
        compile_and_reload(loaded_pipeline)

    def test_task_with_exit_handler(self):

        @dsl.pipeline
        def my_pipeline():
            exit_task = comp()
            foo_platform_set_bar_feature(exit_task, 12)
            with dsl.ExitHandler(exit_task):
                worker_task = comp()
                foo_platform_append_bop_feature(worker_task, 'a')
                baz_platform_set_bat_feature(worker_task, 'hello')

        expected = pipeline_spec_pb2.PlatformSpec()
        json_format.ParseDict(
            {
                'platforms': {
                    'platform_foo': {
                        'deployment_spec': {
                            'executors': {
                                'exec-comp': {
                                    'bar': 12,
                                },
                                'exec-comp-2': {'bop': ['a']},
                            }
                        }
                    },
                    'platform_baz': {
                        'deployment_spec': {
                            'executors': {'exec-comp-2': {'bat': 'hello'}}
                        }
                    },
                }
            },
            expected,
        )
        self.assertEqual(my_pipeline.platform_spec, expected)

        loaded_pipeline = compile_and_reload(my_pipeline)

        self.assertEqual(loaded_pipeline.platform_spec, expected)

        # test that it can be compiled _again_ after reloading (tests YamlComponent internals)
        compile_and_reload(loaded_pipeline)

    def test_pipeline_as_exit_handler(self):

        @dsl.pipeline
        def pipeline1():
            task1 = comp()
            foo_platform_set_bar_feature(task1, 12)
            foo_platform_append_bop_feature(task1, 'element')
            baz_platform_set_bat_feature(task1, 'hello')

        pipeline1_platform_spec = pipeline_spec_pb2.PlatformSpec()
        pipeline1_platform_spec.CopyFrom(pipeline1.platform_spec)

        @dsl.pipeline
        def pipeline2():
            task2 = comp()
            foo_platform_set_bar_feature(task2, 20)
            foo_platform_append_bop_feature(task2, 'element1')
            foo_platform_append_bop_feature(task2, 'element2')

        pipeline2_platform_spec = pipeline_spec_pb2.PlatformSpec()
        pipeline2_platform_spec.CopyFrom(pipeline2.platform_spec)

        @dsl.pipeline
        def my_pipeline():
            exit_task = pipeline1()
            with dsl.ExitHandler(exit_task=exit_task):
                pipeline2()
                task3 = comp()
                foo_platform_set_bar_feature(task3, 20)
                foo_platform_append_bop_feature(task3, 'element3')
                foo_platform_append_bop_feature(task3, 'element4')

        expected = pipeline_spec_pb2.PlatformSpec()
        json_format.ParseDict(
            {
                'platforms': {
                    'platform_foo': {
                        'deployment_spec': {
                            'executors': {
                                'exec-comp': {
                                    'bar': 20,
                                    'bop': ['element1', 'element2'],
                                },
                                'exec-comp-2': {
                                    'bar': 20,
                                    'bop': ['element3', 'element4'],
                                },
                                'exec-comp-3': {'bar': 12, 'bop': ['element']},
                            }
                        }
                    },
                    'platform_baz': {
                        'deployment_spec': {
                            'executors': {'exec-comp-3': {'bat': 'hello'}}
                        }
                    },
                }
            },
            expected,
        )
        self.assertEqual(my_pipeline.platform_spec, expected)

        loaded_pipeline = compile_and_reload(my_pipeline)
        self.assertEqual(loaded_pipeline.platform_spec, expected)

        # pipeline1 and pipeline2 platform specs should be unchanged
        self.assertEqual(pipeline1_platform_spec, pipeline1.platform_spec)
        self.assertEqual(pipeline2_platform_spec, pipeline2.platform_spec)

        # test that it can be compiled _again_ after reloading (tests YamlComponent internals)
        compile_and_reload(loaded_pipeline)

    def test_cannot_compile_to_json(self):

        @dsl.pipeline
        def my_pipeline():
            task = comp()
            foo_platform_set_bar_feature(task, 12)

        with self.assertRaisesRegex(
            ValueError,
            r"Platform-specific features are only supported when serializing to YAML\. Argument for 'package_path' has file extension '\.json'\.",
        ):
            with tempfile.TemporaryDirectory() as tempdir:
                output_yaml = os.path.join(tempdir, 'pipeline.json')
                compiler.Compiler().compile(
                    pipeline_func=my_pipeline, package_path=output_yaml
                )

    def test_cannot_set_platform_specific_config_on_in_memory_pipeline_task(
        self,
    ):

        @dsl.pipeline
        def inner():
            task = comp()

        with self.assertRaisesRegex(
            ValueError,
            r'Platform\-specific features can only be set on primitive components\. Found platform\-specific feature set on a pipeline\.',
        ):

            @dsl.pipeline
            def outer():
                task = inner()
                foo_platform_set_bar_feature(task, 12)

    def test_pipeline_with_workspace_config(self):
        """Test that pipeline config correctly sets the workspace field."""
        config = PipelineConfig(
            workspace=WorkspaceConfig(
                size='10Gi',
                kubernetes=KubernetesWorkspaceConfig(
                    pvcSpecPatch={'accessModes': ['ReadWriteOnce']}
                ),
            )
        )

        @dsl.pipeline(pipeline_config=config)
        def my_pipeline():
            task = comp()

        expected = pipeline_spec_pb2.PlatformSpec()
        json_format.ParseDict(
            {
                'pipelineConfig': {
                    'workspace': {
                        'size': '10Gi',
                        'kubernetes': {
                            'pvcSpecPatch': {'accessModes': ['ReadWriteOnce']}
                        },
                    }
                }
            },
            expected.platforms['kubernetes'],
        )

        self.assertEqual(my_pipeline.platform_spec, expected)

        loaded_pipeline = compile_and_reload(my_pipeline)
        self.assertEqual(loaded_pipeline.platform_spec, expected)

        # test that it can be compiled _again_ after reloading (tests YamlComponent internals)
        compile_and_reload(loaded_pipeline)

    def test_workspace_config_validation(self):
        """Test that workspace size validation works correctly."""
        from kfp.dsl.pipeline_config import WorkspaceConfig

        valid_sizes = [
            '10Gi',
            '1.5Gi',
            '1000Ti',
            '500Mi',
            '2Ki',
            '100k',
            '500m',
            '1e3',
        ]
        for size in valid_sizes:
            with self.subTest(size=size):
                workspace = WorkspaceConfig(size=size)
                self.assertEqual(workspace.size, size)

        # Kubernetes only reads the lowercase kilobyte suffix.
        self.assertEqual(WorkspaceConfig(size='10K').size, '10k')

        with self.assertRaises(ValueError) as context:
            WorkspaceConfig(size='')
        self.assertIn('required and cannot be empty', str(context.exception))

        # Test whitespace-only size raises error
        whitespace_sizes = ['   ', '\t', '\n', '  \t  \n  ']
        for size in whitespace_sizes:
            with self.subTest(size=repr(size)):
                with self.assertRaises(ValueError) as context:
                    WorkspaceConfig(size=size)
                self.assertIn(
                    'required and cannot be empty', str(context.exception)
                )

        # Test None size raises error
        with self.assertRaises(ValueError):
            WorkspaceConfig(size=None)

        # Test invalid size raise error
        invalid_sizes = [
            'abc',
            '10XYZ',
            'Gi',
            '.',
            '1..5Gi',
            '-10Gi',
            '1gi',
            '1GB',
            '1KI',
        ]
        for size in invalid_sizes:
            with self.subTest(invalid_size=size):
                with self.assertRaisesRegex(
                    ValueError,
                    r'Workspace size \".*\" is invalid\. Must be a valid Kubernetes resource quantity \(e\.g\., \"10Gi\", \"500Mi\", \"1Ti\"\)',
                ):
                    WorkspaceConfig(size=size)

        # Test set_size method validation
        workspace = WorkspaceConfig(size='10Gi')

        # Valid size update
        workspace.set_size('20Gi')
        self.assertEqual(workspace.size, '20Gi')

        # Empty size update raises error
        with self.assertRaises(ValueError) as context:
            workspace.set_size('')
        self.assertIn('required and cannot be empty', str(context.exception))

        # Whitespace-only size update raises error
        with self.assertRaises(ValueError) as context:
            workspace.set_size('   ')
        self.assertIn('required and cannot be empty', str(context.exception))

    def test_compile_fails_when_workspace_placeholder_used_without_workspace_config(
        self,
    ):
        """Tests that compilation fails if placeholder is used and no workspace configured."""

        @dsl.component
        def uses_workspace(workspace_path: str) -> str:
            import os

            file_path = os.path.join(workspace_path, 'test.txt')
            os.makedirs(os.path.dirname(file_path), exist_ok=True)
            with open(file_path, 'w') as f:
                f.write('hello')
            return file_path

        # No PipelineConfig provided (i.e., no workspace configured)
        with self.assertRaisesRegex(
            ValueError,
            r'Workspace features are used \(e\.g\., dsl\.WORKSPACE_PATH_PLACEHOLDER\) but PipelineConfig\.workspace\.size is not set\.',
        ):

            @dsl.pipeline
            def my_pipeline():
                uses_workspace(workspace_path=dsl.WORKSPACE_PATH_PLACEHOLDER)

            with tempfile.TemporaryDirectory() as tmpdir:
                output_yaml = os.path.join(tmpdir, 'pipeline.yaml')
                compiler.Compiler().compile(
                    pipeline_func=my_pipeline, package_path=output_yaml
                )

    def test_compile_fails_when_workspace_placeholder_used_in_nested_groups_without_workspace_config(
        self,
    ):
        """Tests that compilation fails if placeholder is used within nested groups and no workspace configured."""

        import os
        import tempfile

        from kfp import compiler, dsl

        @dsl.component
        def gen_int() -> int:
            return 0

        @dsl.component
        def uses_workspace(workspace_path: str) -> str:
            import os as _os

            file_path = _os.path.join(workspace_path, 'nested.txt')
            _os.makedirs(_os.path.dirname(file_path), exist_ok=True)
            with open(file_path, 'w') as f:
                f.write('nested')
            return file_path

        with self.assertRaisesRegex(
            ValueError,
            r'Workspace features are used \(e\.g\., dsl\.WORKSPACE_PATH_PLACEHOLDER\) but PipelineConfig\.workspace\.size is not set\.',
        ):

            @dsl.pipeline
            def my_pipeline():
                x = gen_int()
                with dsl.If(x.output == 0):
                    uses_workspace(
                        workspace_path=dsl.WORKSPACE_PATH_PLACEHOLDER
                    )

            with tempfile.TemporaryDirectory() as tmpdir:
                output_yaml = os.path.join(tmpdir, 'pipeline.yaml')
                compiler.Compiler().compile(
                    pipeline_func=my_pipeline, package_path=output_yaml
                )

    def test_compile_fails_when_workspace_placeholder_used_in_collection_without_workspace_config(
        self,
    ):
        """Tests that compilation fails if a list or dict member uses the placeholder and no workspace is configured."""

        @dsl.component
        def uses_paths(paths: List[str]):
            print(paths)

        @dsl.component
        def uses_config(config: dict):
            print(config)

        def static_list(name: str):
            uses_paths(paths=[name, dsl.WORKSPACE_PATH_PLACEHOLDER + '/model'])

        def constant_list(name: str):
            uses_paths(paths=[dsl.WORKSPACE_PATH_PLACEHOLDER + '/model'])

        def nested_dict(name: str):
            uses_config(
                config={'out': [dsl.WORKSPACE_PATH_PLACEHOLDER + '/model']}
            )

        def mount_path_member(name: str):
            uses_paths(paths=[name, '/kfp-workspace/data'])

        # The driver mounts the workspace for an embedded path too.
        def embedded_mount_path(name: str):
            uses_paths(paths=[name, '--out=/kfp-workspace/data'])

        def search_path(name: str):
            uses_paths(paths=[name, '/opt/lib:/kfp-workspace:/usr/lib'])

        def quoted_mount_path(name: str):
            uses_paths(paths=[name, 'ls "/kfp-workspace"'])

        # A longer name that starts with the mount path isn't the workspace,
        # nor is a URI that contains it.
        @dsl.pipeline
        def similar_name(name: str):
            uses_paths(
                paths=[
                    name,
                    '/kfp-workspace-backup/x',
                    's3://bucket/kfp-workspace/x',
                ]
            )

        for pipeline_func in [
            static_list,
            constant_list,
            nested_dict,
            mount_path_member,
            embedded_mount_path,
            search_path,
            quoted_mount_path,
        ]:
            with self.subTest(pipeline=pipeline_func.__name__):
                with self.assertRaisesRegex(
                    ValueError,
                    r'Workspace features are used \(e\.g\., dsl\.WORKSPACE_PATH_PLACEHOLDER\) but PipelineConfig\.workspace\.size is not set\.',
                ):
                    dsl.pipeline(pipeline_func)

    def test_omitted_workspace_default_requires_workspace_config(self):

        @dsl.component
        def list_default(
            paths: List[str] = [dsl.WORKSPACE_PATH_PLACEHOLDER + '/model'],
        ):
            print(paths)

        @dsl.component
        def string_default(
            path: str = dsl.WORKSPACE_PATH_PLACEHOLDER + '/model',
        ):
            print(path)

        def omitted_list():
            list_default()

        def omitted_string():
            string_default()

        def omitted_in_loop():
            with dsl.ParallelFor([1, 2]):
                list_default()

        workspace = dsl.PipelineConfig(
            workspace=dsl.WorkspaceConfig(size='1Gi')
        )

        # An unset optional pipeline input falls back to the default too.
        def unset_optional_input(paths: Optional[List[str]] = None):
            list_default(paths=paths)

        for pipeline_func in [
            omitted_list,
            omitted_string,
            omitted_in_loop,
            unset_optional_input,
        ]:
            with self.subTest(pipeline=pipeline_func.__name__):
                with self.assertRaisesRegex(
                    ValueError, r'PipelineConfig\.workspace\.size is not set'
                ):
                    dsl.pipeline(pipeline_func)
                dsl.pipeline(pipeline_func, pipeline_config=workspace)

        # A default that the task overrides isn't used.
        @dsl.pipeline
        def overridden():
            list_default(paths=['/data/model'])
            string_default(path='/data/model')

        # Nor is one behind a pipeline input that always has a value.
        @dsl.pipeline
        def bound(required: List[str], path: str = '/data/model'):
            list_default(paths=required)
            string_default(path=path)

    def test_compile_fails_when_importer_download_to_workspace_without_workspace_config(
        self,
    ):
        """Tests that compilation fails if importer uses download_to_workspace without workspace config."""

        import os
        import tempfile

        from kfp import compiler, dsl

        # No PipelineConfig provided (i.e., no workspace configured)
        with self.assertRaisesRegex(
            ValueError,
            r'dsl\.importer\(download_to_workspace=True\) requires PipelineConfig\(workspace=\.\.\.\) on the pipeline\.',
        ):

            @dsl.pipeline
            def my_pipeline():
                dsl.importer(
                    artifact_uri='gs://bucket/file.txt',
                    artifact_class=dsl.Dataset,
                    download_to_workspace=True,
                )

            with tempfile.TemporaryDirectory() as tmpdir:
                output_yaml = os.path.join(tmpdir, 'pipeline.yaml')
                compiler.Compiler().compile(
                    pipeline_func=my_pipeline, package_path=output_yaml
                )

    def test_compile_succeeds_when_importer_download_to_workspace_with_workspace_config(
        self,
    ):
        """Tests that compilation succeeds with both download_to_workspace and workspace config."""

        import os
        import tempfile

        from kfp import compiler, dsl

        @dsl.pipeline(
            pipeline_config=dsl.PipelineConfig(
                workspace=dsl.WorkspaceConfig(size='1Gi')
            )
        )
        def my_pipeline():
            dsl.importer(
                artifact_uri='gs://bucket/file.txt',
                artifact_class=dsl.Dataset,
                download_to_workspace=True,
            )

        with tempfile.TemporaryDirectory() as tmpdir:
            output_yaml = os.path.join(tmpdir, 'pipeline.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_pipeline, package_path=output_yaml
            )
            # Should not raise an error
            self.assertTrue(os.path.exists(output_yaml))

    def test_pipeline_with_ttl_seconds_after_finished(self):
        """ttl_seconds_after_finished → resource_ttl_on_completion (SecondsAfterCompletion)."""

        @dsl.pipeline(
            pipeline_config=dsl.PipelineConfig(ttl_seconds_after_finished=300)
        )
        def my_pipeline():
            comp()

        expected = pipeline_spec_pb2.PlatformSpec()
        json_format.ParseDict(
            {'pipelineConfig': {'resourceTtlOnCompletion': 300}},
            expected.platforms['kubernetes'],
        )

        self.assertEqual(my_pipeline.platform_spec, expected)

        loaded_pipeline = compile_and_reload(my_pipeline)
        self.assertEqual(loaded_pipeline.platform_spec, expected)

    def test_pipeline_with_ttl_seconds_after_success(self):
        """ttl_seconds_after_success → resource_ttl_on_success (SecondsAfterSuccess)."""

        @dsl.pipeline(
            pipeline_config=dsl.PipelineConfig(ttl_seconds_after_success=600)
        )
        def my_pipeline():
            comp()

        expected = pipeline_spec_pb2.PlatformSpec()
        json_format.ParseDict(
            {'pipelineConfig': {'resourceTtlOnSuccess': 600}},
            expected.platforms['kubernetes'],
        )

        self.assertEqual(my_pipeline.platform_spec, expected)

        loaded_pipeline = compile_and_reload(my_pipeline)
        self.assertEqual(loaded_pipeline.platform_spec, expected)

    def test_pipeline_with_ttl_seconds_after_failure(self):
        """ttl_seconds_after_failure → resource_ttl_on_failure (SecondsAfterFailure)."""

        @dsl.pipeline(
            pipeline_config=dsl.PipelineConfig(ttl_seconds_after_failure=120)
        )
        def my_pipeline():
            comp()

        expected = pipeline_spec_pb2.PlatformSpec()
        json_format.ParseDict(
            {'pipelineConfig': {'resourceTtlOnFailure': 120}},
            expected.platforms['kubernetes'],
        )

        self.assertEqual(my_pipeline.platform_spec, expected)

        loaded_pipeline = compile_and_reload(my_pipeline)
        self.assertEqual(loaded_pipeline.platform_spec, expected)

    def test_pipeline_with_all_three_ttl_fields(self):
        """All three TTL fields can be set independently."""

        @dsl.pipeline(
            pipeline_config=dsl.PipelineConfig(
                ttl_seconds_after_finished=300,
                ttl_seconds_after_success=3600,
                ttl_seconds_after_failure=60,
            )
        )
        def my_pipeline():
            comp()

        expected = pipeline_spec_pb2.PlatformSpec()
        json_format.ParseDict(
            {
                'pipelineConfig': {
                    'resourceTtlOnCompletion': 300,
                    'resourceTtlOnSuccess': 3600,
                    'resourceTtlOnFailure': 60,
                }
            },
            expected.platforms['kubernetes'],
        )

        self.assertEqual(my_pipeline.platform_spec, expected)

    def test_pipeline_with_ttl_zero(self):
        """TTL of 0 is accepted but treated as "not set" and not serialized.

        A value of 0 is indistinguishable from the proto3 int32 default, so the
        serializer skips it.  The resulting platform spec contains no
        pipelineConfig entry at all, identical to not setting a TTL.
        """

        @dsl.pipeline(
            pipeline_config=dsl.PipelineConfig(ttl_seconds_after_finished=0)
        )
        def my_pipeline():
            comp()

        # TTL=0 is skipped by the > 0 gate, so the platform spec is empty.
        expected = pipeline_spec_pb2.PlatformSpec()

        self.assertEqual(my_pipeline.platform_spec, expected)

        loaded_pipeline = compile_and_reload(my_pipeline)
        self.assertEqual(loaded_pipeline.platform_spec, expected)

    def test_pipeline_with_ttl_and_workspace(self):
        """TTL and workspace can coexist in PipelineConfig."""
        config = PipelineConfig(
            workspace=WorkspaceConfig(size='10Gi'),
            ttl_seconds_after_finished=3600,
        )

        @dsl.pipeline(pipeline_config=config)
        def my_pipeline():
            comp()

        expected = pipeline_spec_pb2.PlatformSpec()
        json_format.ParseDict(
            {
                'pipelineConfig': {
                    'workspace': {
                        'size': '10Gi',
                        'kubernetes': {'pvcSpecPatch': {}},
                    },
                    'resourceTtlOnCompletion': 3600,
                }
            },
            expected.platforms['kubernetes'],
        )

        self.assertEqual(my_pipeline.platform_spec, expected)

    def test_pipeline_config_ttl_validation_rejects_negative(self):
        """Any negative TTL value should raise ValueError."""
        with self.assertRaisesRegex(ValueError, 'non-negative'):
            dsl.PipelineConfig(ttl_seconds_after_finished=-1)
        with self.assertRaisesRegex(ValueError, 'non-negative'):
            dsl.PipelineConfig(ttl_seconds_after_success=-5)
        with self.assertRaisesRegex(ValueError, 'non-negative'):
            dsl.PipelineConfig(ttl_seconds_after_failure=-100)

    def test_pipeline_config_ttl_validation_rejects_non_int(self):
        """Float, str, and bool TTL values should raise TypeError."""
        with self.assertRaisesRegex(TypeError, 'must be an int'):
            dsl.PipelineConfig(ttl_seconds_after_finished=3.5)
        with self.assertRaisesRegex(TypeError, 'must be an int'):
            dsl.PipelineConfig(ttl_seconds_after_success='300')
        with self.assertRaisesRegex(TypeError, 'must be an int'):
            dsl.PipelineConfig(ttl_seconds_after_failure=True)

    def test_pipeline_config_ttl_validation_rejects_int32_overflow(self):
        """TTL values exceeding int32 max should raise ValueError."""
        with self.assertRaisesRegex(ValueError, '2147483647'):
            dsl.PipelineConfig(ttl_seconds_after_finished=2147483648)

    def test_pipeline_with_active_deadline_seconds(self):
        """active_deadline_seconds → activeDeadlineSeconds in platform spec."""

        @dsl.pipeline(
            pipeline_config=dsl.PipelineConfig(active_deadline_seconds=3600)
        )
        def my_pipeline():
            comp()

        expected = pipeline_spec_pb2.PlatformSpec()
        json_format.ParseDict(
            {'pipelineConfig': {'activeDeadlineSeconds': 3600}},
            expected.platforms['kubernetes'],
        )

        self.assertEqual(my_pipeline.platform_spec, expected)

        loaded_pipeline = compile_and_reload(my_pipeline)
        self.assertEqual(loaded_pipeline.platform_spec, expected)

    def test_pipeline_with_active_deadline_none_omits_field(self):
        """active_deadline_seconds=None (default) produces no platform spec entry."""

        @dsl.pipeline(
            pipeline_config=dsl.PipelineConfig(active_deadline_seconds=None)
        )
        def my_pipeline():
            comp()

        expected = pipeline_spec_pb2.PlatformSpec()

        self.assertEqual(my_pipeline.platform_spec, expected)

        loaded_pipeline = compile_and_reload(my_pipeline)
        self.assertEqual(loaded_pipeline.platform_spec, expected)

    def test_pipeline_with_active_deadline_and_ttl(self):
        """active_deadline_seconds and TTL fields coexist."""

        @dsl.pipeline(
            pipeline_config=dsl.PipelineConfig(
                ttl_seconds_after_finished=300,
                active_deadline_seconds=7200,
            )
        )
        def my_pipeline():
            comp()

        expected = pipeline_spec_pb2.PlatformSpec()
        json_format.ParseDict(
            {
                'pipelineConfig': {
                    'resourceTtlOnCompletion': 300,
                    'activeDeadlineSeconds': 7200,
                }
            },
            expected.platforms['kubernetes'],
        )

        self.assertEqual(my_pipeline.platform_spec, expected)

        loaded_pipeline = compile_and_reload(my_pipeline)
        self.assertEqual(loaded_pipeline.platform_spec, expected)

    def test_pipeline_config_active_deadline_validation_rejects_negative(self):
        """Negative active_deadline_seconds should raise ValueError."""
        with self.assertRaisesRegex(ValueError, 'non-negative'):
            dsl.PipelineConfig(active_deadline_seconds=-1)

    def test_pipeline_config_active_deadline_validation_rejects_non_int(self):
        """Float active_deadline_seconds should raise TypeError."""
        with self.assertRaisesRegex(TypeError, 'must be an int'):
            dsl.PipelineConfig(active_deadline_seconds=3.5)

    def test_pipeline_config_default_has_no_active_deadline(self):
        """Default PipelineConfig should not set active_deadline_seconds."""
        config = dsl.PipelineConfig()
        self.assertIsNone(config.active_deadline_seconds)


class ExtractInputOutputDescription(unittest.TestCase):
    def test_no_descriptions(self):
        from kfp import dsl

        @dsl.component
        def comp(
            string: str,
            in_artifact: Input[Artifact],
            out_artifact: Output[Artifact],
        ) -> str:
            return string

        Outputs = NamedTuple(
            'Outputs',
            out_str=str,
            out_artifact=Artifact,
        )

        @dsl.pipeline
        def my_pipeline(
            string: str,
            in_artifact: Input[Artifact],
        ) -> Outputs:
            t = comp(
                string=string,
                in_artifact=in_artifact,
            )
            return Outputs(
                out_str=t.outputs['Output'],
                out_artifact=t.outputs['out_artifact'],
            )

        pipeline_spec = my_pipeline.pipeline_spec

        # test pipeline
        # check key with assertIn first to prevent false negatives with errored key and easier debugging
        self.assertIn('string', pipeline_spec.root.input_definitions.parameters)
        self.assertEqual(
            pipeline_spec.root.input_definitions.parameters[
                'string'
            ].description,
            '',
        )
        self.assertIn(
            'in_artifact', pipeline_spec.root.input_definitions.artifacts
        )
        self.assertEqual(
            pipeline_spec.root.input_definitions.artifacts[
                'in_artifact'
            ].description,
            '',
        )
        self.assertIn(
            'out_str', pipeline_spec.root.output_definitions.parameters
        )
        self.assertEqual(
            pipeline_spec.root.output_definitions.parameters[
                'out_str'
            ].description,
            '',
        )
        self.assertIn(
            'out_artifact', pipeline_spec.root.output_definitions.artifacts
        )
        self.assertEqual(
            pipeline_spec.root.output_definitions.artifacts[
                'out_artifact'
            ].description,
            '',
        )

        # test component
        # check key with assertIn first to prevent false negatives with errored key and easier debugging
        self.assertIn(
            'string',
            pipeline_spec.components['comp-comp'].input_definitions.parameters,
        )
        self.assertEqual(
            pipeline_spec.components['comp-comp']
            .input_definitions.parameters['string']
            .description,
            '',
        )
        self.assertIn(
            'in_artifact',
            pipeline_spec.components['comp-comp'].input_definitions.artifacts,
        )
        self.assertEqual(
            pipeline_spec.components['comp-comp']
            .input_definitions.artifacts['in_artifact']
            .description,
            '',
        )
        self.assertIn(
            'Output',
            pipeline_spec.components['comp-comp'].output_definitions.parameters,
        )
        self.assertEqual(
            pipeline_spec.components['comp-comp']
            .output_definitions.parameters['Output']
            .description,
            '',
        )
        self.assertIn(
            'out_artifact',
            pipeline_spec.components['comp-comp'].output_definitions.artifacts,
        )
        self.assertEqual(
            pipeline_spec.components['comp-comp']
            .output_definitions.artifacts['out_artifact']
            .description,
            '',
        )

    def test_google_style(self):

        @dsl.component
        def comp(
            string: str,
            in_artifact: Input[Artifact],
            out_artifact: Output[Artifact],
        ) -> str:
            """Component description.

            Args:
                string: Component input string.
                in_artifact: Component input artifact.

            Returns:
                Output: Component output string.
                out_artifact: Component output artifact.
            """
            return string

        Outputs = NamedTuple(
            'Outputs',
            out_str=str,
            out_artifact=Artifact,
        )

        @dsl.pipeline
        def my_pipeline(
            string: str,
            in_artifact: Input[Artifact],
        ) -> Outputs:
            """Pipeline description.

            Args:
                string: Pipeline input string.
                in_artifact: Pipeline input artifact.

            Returns:
                out_str: Pipeline output string.
                out_artifact: Pipeline output artifact.
            """
            t = comp(
                string=string,
                in_artifact=in_artifact,
            )
            return Outputs(
                out_str=t.outputs['Output'],
                out_artifact=t.outputs['out_artifact'],
            )

        pipeline_spec = my_pipeline.pipeline_spec

        # test pipeline
        # check key with assertIn first to prevent false negatives with errored key and easier debugging
        self.assertIn('string', pipeline_spec.root.input_definitions.parameters)
        self.assertEqual(
            pipeline_spec.root.input_definitions.parameters[
                'string'
            ].description,
            'Pipeline input string.',
        )
        self.assertIn(
            'in_artifact', pipeline_spec.root.input_definitions.artifacts
        )
        self.assertEqual(
            pipeline_spec.root.input_definitions.artifacts[
                'in_artifact'
            ].description,
            'Pipeline input artifact.',
        )
        self.assertIn(
            'out_str', pipeline_spec.root.output_definitions.parameters
        )
        self.assertEqual(
            pipeline_spec.root.output_definitions.parameters[
                'out_str'
            ].description,
            'Pipeline output string.',
        )
        self.assertIn(
            'out_artifact', pipeline_spec.root.output_definitions.artifacts
        )
        self.assertEqual(
            pipeline_spec.root.output_definitions.artifacts[
                'out_artifact'
            ].description,
            'Pipeline output artifact.',
        )

        # test component
        # check key with assertIn first to prevent false negatives with errored key and easier debugging
        self.assertIn(
            'string',
            pipeline_spec.components['comp-comp'].input_definitions.parameters,
        )
        self.assertEqual(
            pipeline_spec.components['comp-comp']
            .input_definitions.parameters['string']
            .description,
            'Component input string.',
        )
        self.assertIn(
            'in_artifact',
            pipeline_spec.components['comp-comp'].input_definitions.artifacts,
        )
        self.assertEqual(
            pipeline_spec.components['comp-comp']
            .input_definitions.artifacts['in_artifact']
            .description,
            'Component input artifact.',
        )
        self.assertIn(
            'Output',
            pipeline_spec.components['comp-comp'].output_definitions.parameters,
        )
        self.assertEqual(
            pipeline_spec.components['comp-comp']
            .output_definitions.parameters['Output']
            .description,
            'Component output string.',
        )
        self.assertIn(
            'out_artifact',
            pipeline_spec.components['comp-comp'].output_definitions.artifacts,
        )
        self.assertEqual(
            pipeline_spec.components['comp-comp']
            .output_definitions.artifacts['out_artifact']
            .description,
            'Component output artifact.',
        )

    def test_inner_return_keywords_does_not_mess_up_extraction(self):
        # we do string replacement for Return and Returns, so need to ensure having those words elsewhere plays well with extraction
        @dsl.component
        def comp(
            string: str,
            in_artifact: Input[Artifact],
            out_artifact: Output[Artifact],
        ) -> str:
            """Return Component Returns description.

            Args:
                string: Component Return input string.
                in_artifact: Component Returns input artifact.

            Returns:
                Output: Component output string.
                out_artifact: Component output artifact.
            """
            return string

        Outputs = NamedTuple(
            'Outputs',
            out_str=str,
            out_artifact=Artifact,
        )

        @dsl.pipeline
        def my_pipeline(
            string: str,
            in_artifact: Input[Artifact],
        ) -> Outputs:
            """Pipeline description. Returns

            Args:
                string: Return Pipeline input string. Returns
                in_artifact: Pipeline input Return artifact.

            Returns:
                out_str: Pipeline output string.
                out_artifact: Pipeline output artifact.
            """
            t = comp(
                string=string,
                in_artifact=in_artifact,
            )
            return Outputs(
                out_str=t.outputs['Output'],
                out_artifact=t.outputs['out_artifact'],
            )

        pipeline_spec = my_pipeline.pipeline_spec

        # test pipeline
        # check key with assertIn first to prevent false negatives with errored key and easier debugging
        self.assertIn('string', pipeline_spec.root.input_definitions.parameters)
        self.assertEqual(
            pipeline_spec.root.input_definitions.parameters[
                'string'
            ].description,
            'Return Pipeline input string. Returns',
        )
        self.assertIn(
            'in_artifact', pipeline_spec.root.input_definitions.artifacts
        )
        self.assertEqual(
            pipeline_spec.root.input_definitions.artifacts[
                'in_artifact'
            ].description,
            'Pipeline input Return artifact.',
        )
        self.assertIn(
            'out_str', pipeline_spec.root.output_definitions.parameters
        )
        self.assertEqual(
            pipeline_spec.root.output_definitions.parameters[
                'out_str'
            ].description,
            'Pipeline output string.',
        )
        self.assertIn(
            'out_artifact', pipeline_spec.root.output_definitions.artifacts
        )
        self.assertEqual(
            pipeline_spec.root.output_definitions.artifacts[
                'out_artifact'
            ].description,
            'Pipeline output artifact.',
        )

        # test component
        # check key with assertIn first to prevent false negatives with errored key and easier debugging
        self.assertIn(
            'string',
            pipeline_spec.components['comp-comp'].input_definitions.parameters,
        )
        self.assertEqual(
            pipeline_spec.components['comp-comp']
            .input_definitions.parameters['string']
            .description,
            'Component Return input string.',
        )
        self.assertIn(
            'in_artifact',
            pipeline_spec.components['comp-comp'].input_definitions.artifacts,
        )
        self.assertEqual(
            pipeline_spec.components['comp-comp']
            .input_definitions.artifacts['in_artifact']
            .description,
            'Component Returns input artifact.',
        )
        self.assertIn(
            'Output',
            pipeline_spec.components['comp-comp'].output_definitions.parameters,
        )
        self.assertEqual(
            pipeline_spec.components['comp-comp']
            .output_definitions.parameters['Output']
            .description,
            'Component output string.',
        )
        self.assertIn(
            'out_artifact',
            pipeline_spec.components['comp-comp'].output_definitions.artifacts,
        )
        self.assertEqual(
            pipeline_spec.components['comp-comp']
            .output_definitions.artifacts['out_artifact']
            .description,
            'Component output artifact.',
        )


class TestCannotReturnFromWithinControlFlowGroup(unittest.TestCase):
    def test_condition_raises(self):
        with self.assertRaisesRegex(
            compiler_utils.InvalidTopologyException,
            r'Pipeline outputs may only be returned from the top level of the pipeline function scope\. Got pipeline output from within the control flow group dsl\.Condition\.',
        ):

            @dsl.pipeline
            def my_pipeline(string: str = 'string') -> str:
                with dsl.Condition(string == 'foo'):
                    return print_and_return(text=string).output

    def test_loop_raises(self):

        with self.assertRaisesRegex(
            compiler_utils.InvalidTopologyException,
            r'Pipeline outputs may only be returned from the top level of the pipeline function scope\. Got pipeline output from within the control flow group dsl\.ParallelFor\.',
        ):

            @dsl.pipeline
            def my_pipeline(string: str = 'string') -> str:
                with dsl.ParallelFor([1, 2, 3]):
                    return print_and_return(text=string).output

    def test_exit_handler_raises(self):

        with self.assertRaisesRegex(
            compiler_utils.InvalidTopologyException,
            r'Pipeline outputs may only be returned from the top level of the pipeline function scope\. Got pipeline output from within the control flow group dsl\.ExitHandler\.',
        ):

            @dsl.pipeline
            def my_pipeline(string: str = 'string') -> str:
                with dsl.ExitHandler(print_and_return(text='exit task')):
                    return print_and_return(text=string).output


@dsl.component
def return_float() -> float:
    return 1.0


@dsl.component
def return_bool() -> bool:
    return True


class TestConditionLogic(parameterized.TestCase):
    def test_if(self):

        @dsl.pipeline
        def flip_coin_pipeline():
            flip_coin_task = flip_coin()
            with dsl.If(flip_coin_task.output == 'heads'):
                print_and_return(text='Got heads!')

        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.root.dag.tasks[
                'condition-1'
            ].trigger_policy.condition,
            "inputs.parameter_values['pipelinechannel--flip-coin-Output'] == 'heads'",
        )

    def test_if_else(self):

        @dsl.pipeline
        def flip_coin_pipeline():
            flip_coin_task = flip_coin()
            with dsl.If(flip_coin_task.output == 'heads'):
                print_and_return(text='Got heads!')
            with dsl.Else():
                print_and_return(text='Got tails!')

        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.components[
                'comp-condition-branches-1'
            ]
            .dag.tasks['condition-2']
            .trigger_policy.condition,
            "inputs.parameter_values['pipelinechannel--flip-coin-Output'] == 'heads'",
        )

        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.components[
                'comp-condition-branches-1'
            ]
            .dag.tasks['condition-3']
            .trigger_policy.condition,
            "!(inputs.parameter_values['pipelinechannel--flip-coin-Output'] == 'heads')",
        )

    def test_if_elif_else(self):

        @dsl.pipeline
        def flip_coin_pipeline():
            flip_coin_task = roll_three_sided_die()
            with dsl.If(flip_coin_task.output == 'heads'):
                print_and_return(text='Got heads!')
            with dsl.Elif(flip_coin_task.output == 'tails'):
                print_and_return(text='Got tails!')
            with dsl.Else():
                print_and_return(text='Draw!')

        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.components[
                'comp-condition-branches-1'
            ]
            .dag.tasks['condition-2']
            .trigger_policy.condition,
            "inputs.parameter_values['pipelinechannel--roll-three-sided-die-Output'] == 'heads'",
        )
        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.components[
                'comp-condition-branches-1'
            ]
            .dag.tasks['condition-3']
            .trigger_policy.condition,
            "!(inputs.parameter_values['pipelinechannel--roll-three-sided-die-Output'] == 'heads') && inputs.parameter_values['pipelinechannel--roll-three-sided-die-Output'] == 'tails'",
        )

        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.components[
                'comp-condition-branches-1'
            ]
            .dag.tasks['condition-4']
            .trigger_policy.condition,
            "!(inputs.parameter_values['pipelinechannel--roll-three-sided-die-Output'] == 'heads') && !(inputs.parameter_values['pipelinechannel--roll-three-sided-die-Output'] == 'tails')",
        )

    def test_if_multiple_elif_else(self):

        @dsl.pipeline
        def int_to_string():
            int_task = int_zero_through_three()
            with dsl.If(int_task.output == 0):
                print_and_return(text='Got zero!')
            with dsl.Elif(int_task.output == 1):
                print_and_return(text='Got one!')
            with dsl.Elif(int_task.output == 2):
                print_and_return(text='Got two!')
            with dsl.Else():
                print_and_return(text='Got three!')

        self.assertEqual(
            int_to_string.pipeline_spec.components['comp-condition-branches-1']
            .dag.tasks['condition-2']
            .trigger_policy.condition,
            "int(inputs.parameter_values['pipelinechannel--int-zero-through-three-Output']) == 0",
        )
        self.assertEqual(
            int_to_string.pipeline_spec.components['comp-condition-branches-1']
            .dag.tasks['condition-3']
            .trigger_policy.condition,
            "!(int(inputs.parameter_values['pipelinechannel--int-zero-through-three-Output']) == 0) && int(inputs.parameter_values['pipelinechannel--int-zero-through-three-Output']) == 1",
        )
        self.assertEqual(
            int_to_string.pipeline_spec.components['comp-condition-branches-1']
            .dag.tasks['condition-4']
            .trigger_policy.condition,
            "!(int(inputs.parameter_values['pipelinechannel--int-zero-through-three-Output']) == 0) && !(int(inputs.parameter_values['pipelinechannel--int-zero-through-three-Output']) == 1) && int(inputs.parameter_values['pipelinechannel--int-zero-through-three-Output']) == 2",
        )
        self.assertEqual(
            int_to_string.pipeline_spec.components['comp-condition-branches-1']
            .dag.tasks['condition-5']
            .trigger_policy.condition,
            "!(int(inputs.parameter_values['pipelinechannel--int-zero-through-three-Output']) == 0) && !(int(inputs.parameter_values['pipelinechannel--int-zero-through-three-Output']) == 1) && !(int(inputs.parameter_values['pipelinechannel--int-zero-through-three-Output']) == 2)",
        )

    def test_nested_if_elif_else_with_pipeline_param(self):

        @dsl.pipeline
        def flip_coin_pipeline(confirm: bool):
            int_task = int_zero_through_three()
            heads_task = flip_coin()

            with dsl.If(heads_task.output == 'heads'):
                with dsl.If(int_task.output == 0):
                    print_and_return(text='Got zero!')

                with dsl.Elif(int_task.output == 1):
                    task = print_and_return(text='Got one!')
                    with dsl.If(confirm == True):
                        print_and_return(text='Confirmed: definitely got one.')

                with dsl.Elif(int_task.output == 2):
                    print_and_return(text='Got two!')

                with dsl.Else():
                    print_and_return(text='Got three!')

                # tests that the pipeline wrapper works well with multiple if/elif/else
                with dsl.ParallelFor(['Game #1', 'Game #2']) as game_no:
                    heads_task = flip_coin()
                    with dsl.If(heads_task.output == 'heads'):
                        print_and_return(text=game_no)
                        print_and_return(text='Got heads!')
                    with dsl.Else():
                        print_and_return(text=game_no)
                        print_and_return(text='Got tail!')

        # first group
        ## top level conditions
        ### if
        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.root.dag.tasks[
                'condition-1'
            ].trigger_policy.condition,
            "inputs.parameter_values['pipelinechannel--flip-coin-Output'] == 'heads'",
        )
        ## second level nested conditions
        ### if
        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.components[
                'comp-condition-branches-2'
            ]
            .dag.tasks['condition-3']
            .trigger_policy.condition,
            "int(inputs.parameter_values['pipelinechannel--int-zero-through-three-Output']) == 0",
        )
        ### elif
        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.components[
                'comp-condition-branches-2'
            ]
            .dag.tasks['condition-4']
            .trigger_policy.condition,
            "!(int(inputs.parameter_values['pipelinechannel--int-zero-through-three-Output']) == 0) && int(inputs.parameter_values['pipelinechannel--int-zero-through-three-Output']) == 1",
        )
        ### elif #2
        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.components[
                'comp-condition-branches-2'
            ]
            .dag.tasks['condition-6']
            .trigger_policy.condition,
            "!(int(inputs.parameter_values['pipelinechannel--int-zero-through-three-Output']) == 0) && !(int(inputs.parameter_values['pipelinechannel--int-zero-through-three-Output']) == 1) && int(inputs.parameter_values['pipelinechannel--int-zero-through-three-Output']) == 2",
        )
        ### else
        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.components[
                'comp-condition-branches-2'
            ]
            .dag.tasks['condition-7']
            .trigger_policy.condition,
            "!(int(inputs.parameter_values['pipelinechannel--int-zero-through-three-Output']) == 0) && !(int(inputs.parameter_values['pipelinechannel--int-zero-through-three-Output']) == 1) && !(int(inputs.parameter_values['pipelinechannel--int-zero-through-three-Output']) == 2)",
        )
        ## third level nested conditions
        ### if
        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.components['comp-condition-4']
            .dag.tasks['condition-5']
            .trigger_policy.condition,
            "inputs.parameter_values['pipelinechannel--confirm'] == true",
        )

        # second group

        ## if
        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.components[
                'comp-condition-branches-10'
            ]
            .dag.tasks['condition-11']
            .trigger_policy.condition,
            "inputs.parameter_values['pipelinechannel--flip-coin-2-Output'] == 'heads'",
        )
        ## elif
        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.components[
                'comp-condition-branches-10'
            ]
            .dag.tasks['condition-12']
            .trigger_policy.condition,
            "!(inputs.parameter_values['pipelinechannel--flip-coin-2-Output'] == 'heads')",
        )

    def test_multiple_ifs_permitted(self):

        @dsl.pipeline
        def flip_coin_pipeline():
            flip_coin_task = flip_coin()
            with dsl.If(flip_coin_task.output == 'heads'):
                print_and_return(text='Got heads!')
            with dsl.If(flip_coin_task.output == 'tails'):
                print_and_return(text='Got tails!')

        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.root.dag.tasks[
                'condition-1'
            ].trigger_policy.condition,
            "inputs.parameter_values['pipelinechannel--flip-coin-Output'] == 'heads'",
        )
        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.root.dag.tasks[
                'condition-2'
            ].trigger_policy.condition,
            "inputs.parameter_values['pipelinechannel--flip-coin-Output'] == 'tails'",
        )

    def test_multiple_else_not_permitted(self):
        with self.assertRaisesRegex(
            tasks_group.InvalidControlFlowException,
            r'Cannot use dsl\.Else following another dsl\.Else\. dsl\.Else can only be used following an upstream dsl\.If or dsl\.Elif\.',
        ):

            @dsl.pipeline
            def flip_coin_pipeline():
                flip_coin_task = flip_coin()
                with dsl.If(flip_coin_task.output == 'heads'):
                    print_and_return(text='Got heads!')
                with dsl.Else():
                    print_and_return(text='Got tails!')
                with dsl.Else():
                    print_and_return(text='Got tails!')

    def test_else_no_if_not_supported(self):
        with self.assertRaisesRegex(
            tasks_group.InvalidControlFlowException,
            r'dsl\.Else can only be used following an upstream dsl\.If or dsl\.Elif\.',
        ):

            @dsl.pipeline
            def flip_coin_pipeline():
                with dsl.Else():
                    print_and_return(text='Got unknown')

    def test_elif_no_if_not_supported(self):
        with self.assertRaisesRegex(
            tasks_group.InvalidControlFlowException,
            r'dsl\.Elif can only be used following an upstream dsl\.If or dsl\.Elif\.',
        ):

            @dsl.pipeline
            def flip_coin_pipeline():
                flip_coin_task = flip_coin()
                with dsl.Elif(flip_coin_task.output == 'heads'):
                    print_and_return(text='Got heads!')

    def test_boolean_condition_has_helpful_error(self):
        with self.assertRaisesRegex(
            ValueError,
            r'Got constant boolean True as a condition\. This is likely because the provided condition evaluated immediately\. At least one of the operands must be an output from an upstream task or a pipeline parameter\.',
        ):

            @dsl.pipeline
            def my_pipeline():
                with dsl.Condition('foo' == 'foo'):
                    print_and_return(text='I will always run.')

    def test_boolean_elif_has_helpful_error(self):
        with self.assertRaisesRegex(
            ValueError,
            r'Got constant boolean False as a condition\. This is likely because the provided condition evaluated immediately\. At least one of the operands must be an output from an upstream task or a pipeline parameter\.',
        ):

            @dsl.pipeline
            def my_pipeline(text: str):
                with dsl.If(text == 'foo'):
                    print_and_return(text='I will always run.')
                with dsl.Elif('foo' == 'bar'):
                    print_and_return(text='I will never run.')

    def test_tasks_instantiated_between_if_else_and_elif_permitted(self):

        @dsl.pipeline
        def flip_coin_pipeline():
            flip_coin_task = flip_coin()
            with dsl.If(flip_coin_task.output == 'heads'):
                print_and_return(text='Got heads on coin one!')

            flip_coin_task_2 = flip_coin()

            with dsl.Elif(flip_coin_task_2.output == 'tails'):
                print_and_return(text='Got heads on coin two!')

            flip_coin_task_3 = flip_coin()

            with dsl.Else():
                print_and_return(
                    text=f'Coin three result: {flip_coin_task_3.output}'
                )

        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.components[
                'comp-condition-branches-1'
            ]
            .dag.tasks['condition-2']
            .trigger_policy.condition,
            "inputs.parameter_values['pipelinechannel--flip-coin-Output'] == 'heads'",
        )
        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.components[
                'comp-condition-branches-1'
            ]
            .dag.tasks['condition-3']
            .trigger_policy.condition,
            "!(inputs.parameter_values['pipelinechannel--flip-coin-Output'] == 'heads') && inputs.parameter_values['pipelinechannel--flip-coin-2-Output'] == 'tails'",
        )
        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.components[
                'comp-condition-branches-1'
            ]
            .dag.tasks['condition-4']
            .trigger_policy.condition,
            "!(inputs.parameter_values['pipelinechannel--flip-coin-Output'] == 'heads') && !(inputs.parameter_values['pipelinechannel--flip-coin-2-Output'] == 'tails')",
        )

    def test_other_control_flow_instantiated_between_if_else_not_permitted(
        self,
    ):
        with self.assertRaisesRegex(
            tasks_group.InvalidControlFlowException,
            r'dsl\.Else can only be used following an upstream dsl\.If or dsl\.Elif\.',
        ):

            @dsl.pipeline
            def flip_coin_pipeline():
                flip_coin_task = flip_coin()
                with dsl.If(flip_coin_task.output == 'heads'):
                    print_and_return(text='Got heads!')
                with dsl.ParallelFor(['foo', 'bar']) as item:
                    print_and_return(text=item)
                with dsl.Else():
                    print_and_return(text='Got tails!')

    def _compile_condition(self, condition_fn, condition_cls=dsl.If):

        @dsl.pipeline
        def my_pipeline():
            tasks = {
                'int': return_1(),
                'int2': return_1(),
                'float': return_float(),
                'float2': return_float(),
                'bool': return_bool(),
                'str': flip_coin(),
            }
            if condition_cls is dsl.Elif:
                with dsl.If(tasks['int'].output == 0):
                    print_and_return(text='body-1')
                with dsl.Elif(condition_fn(tasks)):
                    print_and_return(text='body-2')
            else:
                with condition_cls(condition_fn(tasks)):
                    print_and_return(text='body')

        if condition_cls is dsl.Elif:
            return (
                my_pipeline.pipeline_spec.components[
                    'comp-condition-branches-1'
                ]
                .dag.tasks['condition-3']
                .trigger_policy.condition
            )
        return my_pipeline.pipeline_spec.root.dag.tasks[
            'condition-1'
        ].trigger_policy.condition

    @parameterized.named_parameters(
        (
            'int_chan_equals_true',
            lambda t: t['int'].output == True,
            dsl.If,
            "(int(inputs.parameter_values['pipelinechannel--return-1-Output']) != 0) == true",
        ),
        (
            'true_equals_int_chan_reflected',
            lambda t: True == t['int'].output,
            dsl.If,
            "(int(inputs.parameter_values['pipelinechannel--return-1-Output']) != 0) == true",
        ),
        (
            'int_chan_not_equals_true',
            lambda t: t['int'].output != True,
            dsl.If,
            "(int(inputs.parameter_values['pipelinechannel--return-1-Output']) != 0) != true",
        ),
        (
            'int_chan_equals_false',
            lambda t: t['int'].output == False,
            dsl.If,
            "(int(inputs.parameter_values['pipelinechannel--return-1-Output']) != 0) == false",
        ),
        (
            'float_chan_equals_true',
            lambda t: t['float'].output == True,
            dsl.If,
            "(inputs.parameter_values['pipelinechannel--return-float-Output'] != 0.0) == true",
        ),
        (
            'float_chan_equals_false',
            lambda t: t['float'].output == False,
            dsl.If,
            "(inputs.parameter_values['pipelinechannel--return-float-Output'] != 0.0) == false",
        ),
        (
            'float_chan_not_equals_true',
            lambda t: t['float'].output != True,
            dsl.If,
            "(inputs.parameter_values['pipelinechannel--return-float-Output'] != 0.0) != true",
        ),
        (
            'condition_alias_int_chan_equals_true',
            lambda t: t['int'].output == True,
            dsl.Condition,
            "(int(inputs.parameter_values['pipelinechannel--return-1-Output']) != 0) == true",
        ),
        (
            'elif_int_chan_equals_true',
            lambda t: t['int'].output == True,
            dsl.Elif,
            "!(int(inputs.parameter_values['pipelinechannel--return-1-Output']) == 0) && (int(inputs.parameter_values['pipelinechannel--return-1-Output']) != 0) == true",
        ),
        (
            'int_chan_equals_bool_chan',
            lambda t: t['int'].output == t['bool'].output,
            dsl.If,
            "(int(inputs.parameter_values['pipelinechannel--return-1-Output']) != 0) == inputs.parameter_values['pipelinechannel--return-bool-Output']",
        ),
        (
            'bool_chan_equals_one',
            lambda t: t['bool'].output == 1,
            dsl.If,
            "inputs.parameter_values['pipelinechannel--return-bool-Output'] == true",
        ),
        (
            'bool_chan_equals_zero',
            lambda t: t['bool'].output == 0,
            dsl.If,
            "inputs.parameter_values['pipelinechannel--return-bool-Output'] == false",
        ),
        (
            'bool_chan_equals_float_literal',
            lambda t: t['bool'].output == 1.5,
            dsl.If,
            "inputs.parameter_values['pipelinechannel--return-bool-Output'] == true",
        ),
        (
            'one_equals_bool_chan_reflected',
            lambda t: 1 == t['bool'].output,
            dsl.If,
            "inputs.parameter_values['pipelinechannel--return-bool-Output'] == true",
        ),
    )
    def test_numeric_bool_condition_bug_cases(
        self, condition_fn, condition_cls, expected
    ):
        self.assertEqual(
            self._compile_condition(condition_fn, condition_cls), expected
        )

    @parameterized.named_parameters(
        (
            'bool_chan_equals_true',
            lambda t: t['bool'].output == True,
            "inputs.parameter_values['pipelinechannel--return-bool-Output'] == true",
        ),
        (
            'bool_chan_equals_false',
            lambda t: t['bool'].output == False,
            "inputs.parameter_values['pipelinechannel--return-bool-Output'] == false",
        ),
        (
            'int_chan_equals_one',
            lambda t: t['int'].output == 1,
            "int(inputs.parameter_values['pipelinechannel--return-1-Output']) == 1",
        ),
        (
            'int_chan_equals_int_chan',
            lambda t: t['int'].output == t['int2'].output,
            "int(inputs.parameter_values['pipelinechannel--return-1-Output']) == int(inputs.parameter_values['pipelinechannel--return-1-2-Output'])",
        ),
        (
            'float_chan_equals_float_chan',
            lambda t: t['float'].output == t['float2'].output,
            "inputs.parameter_values['pipelinechannel--return-float-Output'] == inputs.parameter_values['pipelinechannel--return-float-2-Output']",
        ),
        (
            'float_chan_equals_literal',
            lambda t: t['float'].output == 1.5,
            "inputs.parameter_values['pipelinechannel--return-float-Output'] == 1.5",
        ),
        (
            'int_chan_equals_float_literal',
            lambda t: t['int'].output == 1.5,
            "double(int(inputs.parameter_values['pipelinechannel--return-1-Output'])) == 1.5",
        ),
        (
            'str_chan_equals_true',
            lambda t: t['str'].output == True,
            "inputs.parameter_values['pipelinechannel--flip-coin-Output'] == 'true'",
        ),
    )
    def test_condition_guard_cases(self, condition_fn, expected):
        self.assertEqual(self._compile_condition(condition_fn), expected)


class TestConditionStringLiteral(parameterized.TestCase):
    @parameterized.parameters(
        ('heads', "'heads'"),
        ("it's", "'it\\'s'"),
        ('C:\\temp', "'C:\\\\temp'"),
        ("\\'", "'\\\\\\''"),
        ('line1\nline2', "'line1\\nline2'"),
        ('line1\r\nline2', "'line1\\r\\nline2'"),
    )
    def test_string_literal_is_escaped(self, literal, expected_cel_literal):
        @dsl.pipeline
        def flip_coin_pipeline():
            flip_coin_task = flip_coin()
            with dsl.If(flip_coin_task.output == literal):
                print_and_return(text='Matched!')

        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.root.dag.tasks[
                'condition-1'
            ].trigger_policy.condition,
            "inputs.parameter_values['pipelinechannel--flip-coin-Output'] == "
            + expected_cel_literal,
        )


class TestDslOneOf(unittest.TestCase):
    # The space of possible tests is very large, so we test a representative set of cases covering the following styles of usage:
    # - upstream conditions: if/else v if/elif/else
    # - data consumed: parameters v artifacts
    # - where dsl.OneOf goes: consumed by task v returned v both
    # - when outputs have different keys: e.g., .output v .outputs[<key>]
    # - how the if/elif/else are nested and at what level they are consumed

    # Data type validation (e.g., dsl.OneOf(artifact, param) fails) and similar is covered in pipeline_channel_test.py.

    # To help narrow the tests further (we already test lots of aspects in the following cases), we choose focus on the dsl.OneOf behavior, not the conditional logic if If/Elif/Else. This is more verbose, but more maintainable and the behavior under test is clearer.

    def test_if_else_returned(self):
        """Uses If and Else branches, parameters passed to dsl.OneOf, dsl.OneOf returned from a pipeline, and different output keys on dsl.OneOf channels."""

        @dsl.pipeline
        def roll_die_pipeline() -> str:
            flip_coin_task = flip_coin()
            with dsl.If(flip_coin_task.output == 'heads'):
                t1 = print_and_return(text='Got heads!')
            with dsl.Else():
                t2 = print_and_return_with_output_key(text='Got tails!')
            return dsl.OneOf(t1.output, t2.outputs['output_key'])

        # hole punched through if
        self.assertEqual(
            roll_die_pipeline.pipeline_spec.components['comp-condition-2']
            .output_definitions.parameters[
                'pipelinechannel--print-and-return-Output'
            ]
            .parameter_type,
            type_utils.STRING,
        )
        # hole punched through else
        self.assertEqual(
            roll_die_pipeline.pipeline_spec.components['comp-condition-3']
            .output_definitions.parameters[
                'pipelinechannel--print-and-return-with-output-key-output_key'
            ]
            .parameter_type,
            type_utils.STRING,
        )
        # condition-branches surfaces
        self.assertEqual(
            roll_die_pipeline.pipeline_spec.components[
                'comp-condition-branches-1'
            ]
            .output_definitions.parameters[
                'pipelinechannel--condition-branches-1-oneof-1'
            ]
            .parameter_type,
            type_utils.STRING,
        )
        parameter_selectors = (
            roll_die_pipeline.pipeline_spec.components[
                'comp-condition-branches-1'
            ]
            .dag.outputs.parameters[
                'pipelinechannel--condition-branches-1-oneof-1'
            ]
            .value_from_oneof.parameter_selectors
        )

        self.assertEqual(
            parameter_selectors[0],
            pipeline_spec_pb2.DagOutputsSpec.ParameterSelectorSpec(
                output_parameter_key='pipelinechannel--print-and-return-Output',
                producer_subtask='condition-2',
            ),
        )
        self.assertEqual(
            parameter_selectors[1],
            pipeline_spec_pb2.DagOutputsSpec.ParameterSelectorSpec(
                output_parameter_key='pipelinechannel--print-and-return-with-output-key-output_key',
                producer_subtask='condition-3',
            ),
        )
        # surfaced as output
        self.assertEqual(
            roll_die_pipeline.pipeline_spec.root.dag.outputs.parameters[
                'Output'
            ].value_from_parameter,
            pipeline_spec_pb2.DagOutputsSpec.ParameterSelectorSpec(
                producer_subtask='condition-branches-1',
                output_parameter_key='pipelinechannel--condition-branches-1-oneof-1',
            ),
        )

    def test_if_elif_else_returned(self):
        """Uses If, Elif, and Else branches, parameters passed to dsl.OneOf, dsl.OneOf returned from a pipeline, and different output keys on dsl.OneOf channels."""

        @dsl.pipeline
        def roll_die_pipeline() -> str:
            flip_coin_task = roll_three_sided_die()
            with dsl.If(flip_coin_task.output == 'heads'):
                t1 = print_and_return(text='Got heads!')
            with dsl.Elif(flip_coin_task.output == 'tails'):
                t2 = print_and_return(text='Got tails!')
            with dsl.Else():
                t3 = print_and_return_with_output_key(text='Draw!')
            return dsl.OneOf(t1.output, t2.output, t3.outputs['output_key'])

        # hole punched through if
        self.assertEqual(
            roll_die_pipeline.pipeline_spec.components['comp-condition-2']
            .output_definitions.parameters[
                'pipelinechannel--print-and-return-Output'
            ]
            .parameter_type,
            type_utils.STRING,
        )
        # hole punched through elif
        self.assertEqual(
            roll_die_pipeline.pipeline_spec.components['comp-condition-3']
            .output_definitions.parameters[
                'pipelinechannel--print-and-return-2-Output'
            ]
            .parameter_type,
            type_utils.STRING,
        )
        # hole punched through else
        self.assertEqual(
            roll_die_pipeline.pipeline_spec.components['comp-condition-4']
            .output_definitions.parameters[
                'pipelinechannel--print-and-return-with-output-key-output_key'
            ]
            .parameter_type,
            type_utils.STRING,
        )
        # condition-branches surfaces
        self.assertEqual(
            roll_die_pipeline.pipeline_spec.components[
                'comp-condition-branches-1'
            ]
            .output_definitions.parameters[
                'pipelinechannel--condition-branches-1-oneof-1'
            ]
            .parameter_type,
            type_utils.STRING,
        )
        parameter_selectors = (
            roll_die_pipeline.pipeline_spec.components[
                'comp-condition-branches-1'
            ]
            .dag.outputs.parameters[
                'pipelinechannel--condition-branches-1-oneof-1'
            ]
            .value_from_oneof.parameter_selectors
        )
        self.assertEqual(
            parameter_selectors[0],
            pipeline_spec_pb2.DagOutputsSpec.ParameterSelectorSpec(
                output_parameter_key='pipelinechannel--print-and-return-Output',
                producer_subtask='condition-2',
            ),
        )
        self.assertEqual(
            parameter_selectors[1],
            pipeline_spec_pb2.DagOutputsSpec.ParameterSelectorSpec(
                output_parameter_key='pipelinechannel--print-and-return-2-Output',
                producer_subtask='condition-3',
            ),
        )
        self.assertEqual(
            parameter_selectors[2],
            pipeline_spec_pb2.DagOutputsSpec.ParameterSelectorSpec(
                output_parameter_key='pipelinechannel--print-and-return-with-output-key-output_key',
                producer_subtask='condition-4',
            ),
        )
        # surfaced as output
        self.assertEqual(
            roll_die_pipeline.pipeline_spec.root.dag.outputs.parameters[
                'Output'
            ].value_from_parameter,
            pipeline_spec_pb2.DagOutputsSpec.ParameterSelectorSpec(
                producer_subtask='condition-branches-1',
                output_parameter_key='pipelinechannel--condition-branches-1-oneof-1',
            ),
        )

    def test_if_elif_else_consumed(self):
        """Uses If, Elif, and Else branches, parameters passed to dsl.OneOf, dsl.OneOf passed to a consumer task, and different output keys on dsl.OneOf channels."""

        @dsl.pipeline
        def roll_die_pipeline():
            flip_coin_task = roll_three_sided_die()
            with dsl.If(flip_coin_task.output == 'heads'):
                t1 = print_and_return(text='Got heads!')
            with dsl.Elif(flip_coin_task.output == 'tails'):
                t2 = print_and_return(text='Got tails!')
            with dsl.Else():
                t3 = print_and_return_with_output_key(text='Draw!')
            print_and_return(
                text=dsl.OneOf(t1.output, t2.output, t3.outputs['output_key'])
            )

        # hole punched through if
        self.assertEqual(
            roll_die_pipeline.pipeline_spec.components['comp-condition-2']
            .output_definitions.parameters[
                'pipelinechannel--print-and-return-Output'
            ]
            .parameter_type,
            type_utils.STRING,
        )
        # hole punched through elif
        self.assertEqual(
            roll_die_pipeline.pipeline_spec.components['comp-condition-3']
            .output_definitions.parameters[
                'pipelinechannel--print-and-return-2-Output'
            ]
            .parameter_type,
            type_utils.STRING,
        )
        # hole punched through else
        self.assertEqual(
            roll_die_pipeline.pipeline_spec.components['comp-condition-4']
            .output_definitions.parameters[
                'pipelinechannel--print-and-return-with-output-key-output_key'
            ]
            .parameter_type,
            type_utils.STRING,
        )
        # condition-branches surfaces
        self.assertEqual(
            roll_die_pipeline.pipeline_spec.components[
                'comp-condition-branches-1'
            ]
            .output_definitions.parameters[
                'pipelinechannel--condition-branches-1-oneof-1'
            ]
            .parameter_type,
            type_utils.STRING,
        )
        parameter_selectors = (
            roll_die_pipeline.pipeline_spec.components[
                'comp-condition-branches-1'
            ]
            .dag.outputs.parameters[
                'pipelinechannel--condition-branches-1-oneof-1'
            ]
            .value_from_oneof.parameter_selectors
        )
        self.assertEqual(
            parameter_selectors[0],
            pipeline_spec_pb2.DagOutputsSpec.ParameterSelectorSpec(
                output_parameter_key='pipelinechannel--print-and-return-Output',
                producer_subtask='condition-2',
            ),
        )
        self.assertEqual(
            parameter_selectors[1],
            pipeline_spec_pb2.DagOutputsSpec.ParameterSelectorSpec(
                output_parameter_key='pipelinechannel--print-and-return-2-Output',
                producer_subtask='condition-3',
            ),
        )
        self.assertEqual(
            parameter_selectors[2],
            pipeline_spec_pb2.DagOutputsSpec.ParameterSelectorSpec(
                output_parameter_key='pipelinechannel--print-and-return-with-output-key-output_key',
                producer_subtask='condition-4',
            ),
        )
        # consumed from condition-branches
        self.assertEqual(
            roll_die_pipeline.pipeline_spec.root.dag.tasks['print-and-return-3']
            .inputs.parameters['text']
            .task_output_parameter,
            pipeline_spec_pb2.TaskInputsSpec.InputParameterSpec.TaskOutputParameterSpec(
                producer_task='condition-branches-1',
                output_parameter_key='pipelinechannel--condition-branches-1-oneof-1',
            ),
        )

    def test_if_else_consumed_and_returned(self):
        """Uses If, Elif, and Else branches, parameters passed to dsl.OneOf, and dsl.OneOf passed to a consumer task and returned from the pipeline."""

        @dsl.pipeline
        def flip_coin_pipeline() -> str:
            flip_coin_task = flip_coin()
            with dsl.If(flip_coin_task.output == 'heads'):
                print_task_1 = print_and_return(text='Got heads!')
            with dsl.Else():
                print_task_2 = print_and_return(text='Got tails!')
            x = dsl.OneOf(print_task_1.output, print_task_2.output)
            print_and_return(text=x)
            return x

        # hole punched through if
        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.components['comp-condition-2']
            .output_definitions.parameters[
                'pipelinechannel--print-and-return-Output'
            ]
            .parameter_type,
            type_utils.STRING,
        )
        # hole punched through else
        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.components['comp-condition-3']
            .output_definitions.parameters[
                'pipelinechannel--print-and-return-2-Output'
            ]
            .parameter_type,
            type_utils.STRING,
        )
        # condition-branches surfaces
        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.components[
                'comp-condition-branches-1'
            ]
            .output_definitions.parameters[
                'pipelinechannel--condition-branches-1-oneof-1'
            ]
            .parameter_type,
            type_utils.STRING,
        )
        parameter_selectors = (
            flip_coin_pipeline.pipeline_spec.components[
                'comp-condition-branches-1'
            ]
            .dag.outputs.parameters[
                'pipelinechannel--condition-branches-1-oneof-1'
            ]
            .value_from_oneof.parameter_selectors
        )
        self.assertEqual(
            parameter_selectors[0],
            pipeline_spec_pb2.DagOutputsSpec.ParameterSelectorSpec(
                output_parameter_key='pipelinechannel--print-and-return-Output',
                producer_subtask='condition-2',
            ),
        )
        self.assertEqual(
            parameter_selectors[1],
            pipeline_spec_pb2.DagOutputsSpec.ParameterSelectorSpec(
                output_parameter_key='pipelinechannel--print-and-return-2-Output',
                producer_subtask='condition-3',
            ),
        )
        # consumed from condition-branches
        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.root.dag.tasks[
                'print-and-return-3'
            ]
            .inputs.parameters['text']
            .task_output_parameter,
            pipeline_spec_pb2.TaskInputsSpec.InputParameterSpec.TaskOutputParameterSpec(
                producer_task='condition-branches-1',
                output_parameter_key='pipelinechannel--condition-branches-1-oneof-1',
            ),
        )

        # surfaced as output
        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.root.dag.outputs.parameters[
                'Output'
            ].value_from_parameter,
            pipeline_spec_pb2.DagOutputsSpec.ParameterSelectorSpec(
                producer_subtask='condition-branches-1',
                output_parameter_key='pipelinechannel--condition-branches-1-oneof-1',
            ),
        )

    def test_if_else_consumed_and_returned_artifacts(self):
        """Uses If, Elif, and Else branches, artifacts passed to dsl.OneOf, and dsl.OneOf passed to a consumer task and returned from the pipeline."""

        @dsl.pipeline
        def flip_coin_pipeline() -> Artifact:
            flip_coin_task = flip_coin()
            with dsl.If(flip_coin_task.output == 'heads'):
                print_task_1 = print_and_return_as_artifact(text='Got heads!')
            with dsl.Else():
                print_task_2 = print_and_return_as_artifact(text='Got tails!')
            x = dsl.OneOf(print_task_1.outputs['a'], print_task_2.outputs['a'])
            print_artifact(a=x)
            return x

        # hole punched through if
        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.components['comp-condition-2']
            .output_definitions.artifacts[
                'pipelinechannel--print-and-return-as-artifact-a'
            ]
            .artifact_type.schema_title,
            'system.Artifact',
        )
        # hole punched through else
        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.components['comp-condition-3']
            .output_definitions.artifacts[
                'pipelinechannel--print-and-return-as-artifact-2-a'
            ]
            .artifact_type.schema_title,
            'system.Artifact',
        )
        # condition-branches surfaces
        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.components[
                'comp-condition-branches-1'
            ]
            .output_definitions.artifacts[
                'pipelinechannel--condition-branches-1-oneof-1'
            ]
            .artifact_type.schema_title,
            'system.Artifact',
        )
        artifact_selectors = (
            flip_coin_pipeline.pipeline_spec.components[
                'comp-condition-branches-1'
            ]
            .dag.outputs.artifacts[
                'pipelinechannel--condition-branches-1-oneof-1'
            ]
            .artifact_selectors
        )
        self.assertEqual(
            artifact_selectors[0],
            pipeline_spec_pb2.DagOutputsSpec.ArtifactSelectorSpec(
                output_artifact_key='pipelinechannel--print-and-return-as-artifact-a',
                producer_subtask='condition-2',
            ),
        )
        self.assertEqual(
            artifact_selectors[1],
            pipeline_spec_pb2.DagOutputsSpec.ArtifactSelectorSpec(
                output_artifact_key='pipelinechannel--print-and-return-as-artifact-2-a',
                producer_subtask='condition-3',
            ),
        )

        # consumed from condition-branches
        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.root.dag.tasks['print-artifact']
            .inputs.artifacts['a']
            .task_output_artifact,
            pipeline_spec_pb2.TaskInputsSpec.InputArtifactSpec.TaskOutputArtifactSpec(
                producer_task='condition-branches-1',
                output_artifact_key='pipelinechannel--condition-branches-1-oneof-1',
            ),
        )

        # surfaced as output
        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.root.dag.outputs.artifacts[
                'Output'
            ].artifact_selectors[0],
            pipeline_spec_pb2.DagOutputsSpec.ArtifactSelectorSpec(
                producer_subtask='condition-branches-1',
                output_artifact_key='pipelinechannel--condition-branches-1-oneof-1',
            ),
        )

    def test_nested_under_condition_consumed(self):
        """Uses If, Else, and OneOf nested under a parent If."""

        @dsl.pipeline
        def flip_coin_pipeline(execute_pipeline: bool):
            with dsl.If(execute_pipeline == True):
                flip_coin_task = flip_coin()
                with dsl.If(flip_coin_task.output == 'heads'):
                    print_task_1 = print_and_return_as_artifact(
                        text='Got heads!'
                    )
                with dsl.Else():
                    print_task_2 = print_and_return_as_artifact(
                        text='Got tails!'
                    )
                x = dsl.OneOf(
                    print_task_1.outputs['a'], print_task_2.outputs['a']
                )
                print_artifact(a=x)
                # test can be consumed multiple times from same oneof object
                print_artifact(a=x)
                y = dsl.OneOf(
                    print_task_1.outputs['a'], print_task_2.outputs['a']
                )
                # test can be consumed multiple times from different equivalent oneof objects
                print_artifact(a=y)

        # hole punched through if
        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.components['comp-condition-3']
            .output_definitions.artifacts[
                'pipelinechannel--print-and-return-as-artifact-a'
            ]
            .artifact_type.schema_title,
            'system.Artifact',
        )
        # hole punched through else
        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.components['comp-condition-4']
            .output_definitions.artifacts[
                'pipelinechannel--print-and-return-as-artifact-2-a'
            ]
            .artifact_type.schema_title,
            'system.Artifact',
        )
        # condition-branches surfaces
        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.components[
                'comp-condition-branches-2'
            ]
            .output_definitions.artifacts[
                'pipelinechannel--condition-branches-2-oneof-1'
            ]
            .artifact_type.schema_title,
            'system.Artifact',
        )
        artifact_selectors = (
            flip_coin_pipeline.pipeline_spec.components[
                'comp-condition-branches-2'
            ]
            .dag.outputs.artifacts[
                'pipelinechannel--condition-branches-2-oneof-1'
            ]
            .artifact_selectors
        )
        self.assertEqual(
            artifact_selectors[0],
            pipeline_spec_pb2.DagOutputsSpec.ArtifactSelectorSpec(
                output_artifact_key='pipelinechannel--print-and-return-as-artifact-a',
                producer_subtask='condition-3',
            ),
        )
        self.assertEqual(
            artifact_selectors[1],
            pipeline_spec_pb2.DagOutputsSpec.ArtifactSelectorSpec(
                output_artifact_key='pipelinechannel--print-and-return-as-artifact-2-a',
                producer_subtask='condition-4',
            ),
        )
        # consumed from condition-branches
        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.components['comp-condition-1']
            .dag.tasks['print-artifact']
            .inputs.artifacts['a']
            .task_output_artifact,
            pipeline_spec_pb2.TaskInputsSpec.InputArtifactSpec.TaskOutputArtifactSpec(
                producer_task='condition-branches-2',
                output_artifact_key='pipelinechannel--condition-branches-2-oneof-1',
            ),
        )

    def test_nested_under_condition_returned_raises(self):
        with self.assertRaisesRegex(
            compiler_utils.InvalidTopologyException,
            r'Pipeline outputs may only be returned from the top level of the pipeline function scope\. Got pipeline output dsl\.OneOf from within the control flow group dsl\.If\.',
        ):

            @dsl.pipeline
            def flip_coin_pipeline(execute_pipeline: bool):
                with dsl.If(execute_pipeline == True):
                    flip_coin_task = flip_coin()
                    with dsl.If(flip_coin_task.output == 'heads'):
                        print_task_1 = print_and_return_as_artifact(
                            text='Got heads!'
                        )
                    with dsl.Else():
                        print_task_2 = print_and_return_as_artifact(
                            text='Got tails!'
                        )
                    return dsl.OneOf(
                        print_task_1.outputs['a'], print_task_2.outputs['a']
                    )

    def test_deeply_nested_consumed(self):
        """Uses If, Elif, Else, and OneOf deeply nested within multiple dub-DAGs."""

        @dsl.pipeline
        def flip_coin_pipeline(execute_pipeline: bool):
            with dsl.ExitHandler(cleanup()):
                with dsl.ParallelFor([1, 2, 3]):
                    with dsl.If(execute_pipeline == True):
                        flip_coin_task = flip_coin()
                        with dsl.If(flip_coin_task.output == 'heads'):
                            print_task_1 = print_and_return_as_artifact(
                                text='Got heads!'
                            )
                        with dsl.Else():
                            print_task_2 = print_and_return_as_artifact(
                                text='Got tails!'
                            )
                        x = dsl.OneOf(
                            print_task_1.outputs['a'], print_task_2.outputs['a']
                        )
                        print_artifact(a=x)

        self.assertIn(
            'condition-branches-5',
            flip_coin_pipeline.pipeline_spec.components[
                'comp-condition-4'
            ].dag.tasks,
        )
        # consumed from condition-branches
        self.assertEqual(
            flip_coin_pipeline.pipeline_spec.components['comp-condition-4']
            .dag.tasks['print-artifact']
            .inputs.artifacts['a']
            .task_output_artifact,
            pipeline_spec_pb2.TaskInputsSpec.InputArtifactSpec.TaskOutputArtifactSpec(
                producer_task='condition-branches-5',
                output_artifact_key='pipelinechannel--condition-branches-5-oneof-1',
            ),
        )

    def test_deeply_nested_returned_raises(self):

        with self.assertRaisesRegex(
            compiler_utils.InvalidTopologyException,
            r'Pipeline outputs may only be returned from the top level of the pipeline function scope\. Got pipeline output dsl\.OneOf from within the control flow group dsl\.ParallelFor\.',
        ):

            @dsl.pipeline
            def flip_coin_pipeline(execute_pipeline: bool) -> str:
                with dsl.ExitHandler(cleanup()):
                    with dsl.If(execute_pipeline == True):
                        with dsl.ParallelFor([1, 2, 3]):
                            flip_coin_task = flip_coin()
                            with dsl.If(flip_coin_task.output == 'heads'):
                                print_task_1 = print_and_return_as_artifact(
                                    text='Got heads!'
                                )
                            with dsl.Else():
                                print_task_2 = print_and_return_as_artifact(
                                    text='Got tails!'
                                )
                            return dsl.OneOf(
                                print_task_1.outputs['a'],
                                print_task_2.outputs['a'],
                            )

    def test_consume_at_wrong_level(self):

        with self.assertRaisesRegex(
            compiler_utils.InvalidTopologyException,
            r'Illegal task dependency across DSL context managers\. A downstream task cannot depend on an upstream task within a dsl\.If context unless the downstream is within that context too\. Found task print-artifact which depends on upstream task condition-branches-5 within an uncommon dsl\.If context\.',
        ):

            @dsl.pipeline
            def flip_coin_pipeline(execute_pipeline: bool):
                with dsl.ExitHandler(cleanup()):
                    with dsl.ParallelFor([1, 2, 3]):
                        with dsl.If(execute_pipeline == True):
                            flip_coin_task = flip_coin()
                            with dsl.If(flip_coin_task.output == 'heads'):
                                print_task_1 = print_and_return_as_artifact(
                                    text='Got heads!'
                                )
                            with dsl.Else():
                                print_task_2 = print_and_return_as_artifact(
                                    text='Got tails!'
                                )
                            x = dsl.OneOf(
                                print_task_1.outputs['a'],
                                print_task_2.outputs['a'],
                            )
                        # this is one level dedented from the permitted case
                        print_artifact(a=x)

    def test_return_at_wrong_level(self):
        with self.assertRaisesRegex(
            compiler_utils.InvalidTopologyException,
            r'Pipeline outputs may only be returned from the top level of the pipeline function scope\. Got pipeline output dsl\.OneOf from within the control flow group dsl\.If\.',
        ):

            @dsl.pipeline
            def flip_coin_pipeline(execute_pipeline: bool):
                with dsl.If(execute_pipeline == True):
                    flip_coin_task = flip_coin()
                    with dsl.If(flip_coin_task.output == 'heads'):
                        print_task_1 = print_and_return_as_artifact(
                            text='Got heads!'
                        )
                    with dsl.Else():
                        print_task_2 = print_and_return_as_artifact(
                            text='Got tails!'
                        )
                # this is returned at the right level, but not permitted since it's still effectively returning from within the dsl.If group
                return dsl.OneOf(
                    print_task_1.outputs['a'], print_task_2.outputs['a']
                )

    def test_oneof_in_condition(self):
        """Tests that dsl.OneOf's channel can be consumed in a downstream group nested one level"""

        @dsl.pipeline
        def roll_die_pipeline(repeat_on: str = 'Got heads!'):
            flip_coin_task = roll_three_sided_die()
            with dsl.If(flip_coin_task.output == 'heads'):
                t1 = print_and_return(text='Got heads!')
            with dsl.Elif(flip_coin_task.output == 'tails'):
                t2 = print_and_return(text='Got tails!')
            with dsl.Else():
                t3 = print_and_return_with_output_key(text='Draw!')
            x = dsl.OneOf(t1.output, t2.output, t3.outputs['output_key'])

            with dsl.If(x == repeat_on):
                print_and_return(text=x)

        # condition-branches surfaces
        self.assertEqual(
            roll_die_pipeline.pipeline_spec.components[
                'comp-condition-branches-1'
            ]
            .output_definitions.parameters[
                'pipelinechannel--condition-branches-1-oneof-1'
            ]
            .parameter_type,
            type_utils.STRING,
        )
        parameter_selectors = (
            roll_die_pipeline.pipeline_spec.components[
                'comp-condition-branches-1'
            ]
            .dag.outputs.parameters[
                'pipelinechannel--condition-branches-1-oneof-1'
            ]
            .value_from_oneof.parameter_selectors
        )
        self.assertEqual(
            parameter_selectors[0],
            pipeline_spec_pb2.DagOutputsSpec.ParameterSelectorSpec(
                output_parameter_key='pipelinechannel--print-and-return-Output',
                producer_subtask='condition-2',
            ),
        )
        self.assertEqual(
            parameter_selectors[1],
            pipeline_spec_pb2.DagOutputsSpec.ParameterSelectorSpec(
                output_parameter_key='pipelinechannel--print-and-return-2-Output',
                producer_subtask='condition-3',
            ),
        )
        self.assertEqual(
            parameter_selectors[2],
            pipeline_spec_pb2.DagOutputsSpec.ParameterSelectorSpec(
                output_parameter_key='pipelinechannel--print-and-return-with-output-key-output_key',
                producer_subtask='condition-4',
            ),
        )
        # condition points to correct upstream output
        self.assertEqual(
            roll_die_pipeline.pipeline_spec.root.dag.tasks[
                'condition-5'
            ].trigger_policy.condition,
            "inputs.parameter_values['pipelinechannel--condition-branches-1-pipelinechannel--condition-branches-1-oneof-1'] == inputs.parameter_values['pipelinechannel--repeat_on']",
        )

    def test_consumed_in_nested_groups(self):
        """Tests that dsl.OneOf's channel can be consumed in a downstream group nested multiple levels"""

        @dsl.pipeline
        def roll_die_pipeline(
            repeat: bool = True,
            rounds: List[str] = ['a', 'b', 'c'],
        ):
            flip_coin_task = roll_three_sided_die()
            with dsl.If(flip_coin_task.output == 'heads'):
                t1 = print_and_return(text='Got heads!')
            with dsl.Elif(flip_coin_task.output == 'tails'):
                t2 = print_and_return(text='Got tails!')
            with dsl.Else():
                t3 = print_and_return_with_output_key(text='Draw!')
            x = dsl.OneOf(t1.output, t2.output, t3.outputs['output_key'])

            with dsl.ParallelFor(rounds):
                with dsl.If(repeat == True):
                    print_and_return(text=x)

        # condition-branches surfaces
        self.assertEqual(
            roll_die_pipeline.pipeline_spec.components[
                'comp-condition-branches-1'
            ]
            .output_definitions.parameters[
                'pipelinechannel--condition-branches-1-oneof-1'
            ]
            .parameter_type,
            type_utils.STRING,
        )
        parameter_selectors = (
            roll_die_pipeline.pipeline_spec.components[
                'comp-condition-branches-1'
            ]
            .dag.outputs.parameters[
                'pipelinechannel--condition-branches-1-oneof-1'
            ]
            .value_from_oneof.parameter_selectors
        )
        self.assertEqual(
            parameter_selectors[0],
            pipeline_spec_pb2.DagOutputsSpec.ParameterSelectorSpec(
                output_parameter_key='pipelinechannel--print-and-return-Output',
                producer_subtask='condition-2',
            ),
        )
        self.assertEqual(
            parameter_selectors[1],
            pipeline_spec_pb2.DagOutputsSpec.ParameterSelectorSpec(
                output_parameter_key='pipelinechannel--print-and-return-2-Output',
                producer_subtask='condition-3',
            ),
        )
        self.assertEqual(
            parameter_selectors[2],
            pipeline_spec_pb2.DagOutputsSpec.ParameterSelectorSpec(
                output_parameter_key='pipelinechannel--print-and-return-with-output-key-output_key',
                producer_subtask='condition-4',
            ),
        )
        # condition points to correct upstream output
        self.assertEqual(
            roll_die_pipeline.pipeline_spec.components['comp-condition-6']
            .input_definitions.parameters[
                'pipelinechannel--condition-branches-1-pipelinechannel--condition-branches-1-oneof-1'
            ]
            .parameter_type,
            type_utils.STRING,
        )
        # inner task consumes from condition input parameter
        self.assertEqual(
            roll_die_pipeline.pipeline_spec.components['comp-condition-6']
            .dag.tasks['print-and-return-3']
            .inputs.parameters['text']
            .component_input_parameter,
            'pipelinechannel--condition-branches-1-pipelinechannel--condition-branches-1-oneof-1',
        )

    def test_oneof_in_fstring(self):
        with self.assertRaisesRegex(
            NotImplementedError,
            r'dsl\.OneOf does not support string interpolation\.',
        ):

            @dsl.pipeline
            def roll_die_pipeline():
                flip_coin_task = roll_three_sided_die()
                with dsl.If(flip_coin_task.output == 'heads'):
                    t1 = print_and_return(text='Got heads!')
                with dsl.Elif(flip_coin_task.output == 'tails'):
                    t2 = print_and_return(text='Got tails!')
                with dsl.Else():
                    t3 = print_and_return_with_output_key(text='Draw!')
                print_and_return(
                    text=f'Final result: {dsl.OneOf(t1.output, t2.output, t3.outputs["output_key"])}'
                )

    def test_type_checking_parameters(self):
        with self.assertRaisesRegex(
            type_utils.InconsistentTypeException,
            "Incompatible argument passed to the input 'val' of component 'print-int': Argument type 'STRING' is incompatible with the input type 'NUMBER_INTEGER'",
        ):

            @dsl.component
            def print_int(val: int):
                print(val)

            @dsl.pipeline
            def roll_die_pipeline():
                flip_coin_task = roll_three_sided_die()
                with dsl.If(flip_coin_task.output == 'heads'):
                    t1 = print_and_return(text='Got heads!')
                with dsl.Elif(flip_coin_task.output == 'tails'):
                    t2 = print_and_return(text='Got tails!')
                with dsl.Else():
                    t3 = print_and_return_with_output_key(text='Draw!')
                print_int(
                    val=dsl.OneOf(
                        t1.output, t2.output, t3.outputs['output_key']
                    )
                )

    def test_oneof_of_oneof(self):
        with self.assertRaisesRegex(
            ValueError,
            r'dsl.OneOf cannot be used inside of another dsl\.OneOf\.',
        ):

            @dsl.pipeline
            def roll_die_pipeline() -> str:
                outer_flip_coin_task = flip_coin()
                with dsl.If(outer_flip_coin_task.output == 'heads'):
                    inner_flip_coin_task = flip_coin()
                    with dsl.If(inner_flip_coin_task.output == 'heads'):
                        t1 = print_and_return(text='Got heads!')
                    with dsl.Else():
                        t2 = print_and_return(text='Got tails!')
                    t3 = dsl.OneOf(t1.output, t2.output)
                with dsl.Else():
                    t4 = print_and_return(text='First flip was not heads!')
                return dsl.OneOf(t3, t4.output)


class TestComplexChannelTypesInFString(unittest.TestCase):
    """Regression tests for #14479: PipelineChannels with complex types
    (containing brackets, commas, @) embedded in an f-string must resolve
    to a real runtime parameter reference and register a task dependency,
    not leak the raw {{channel:...}} placeholder into the compiled spec."""

    def test_list_str_type_in_fstring(self):

        @dsl.component
        def produce_list() -> List[str]:
            return ['a', 'b']

        @dsl.component
        def consume_string(s: str) -> str:
            return s

        @dsl.pipeline(name='pipeline-with-list-str-in-fstring')
        def my_pipeline():
            list_task = produce_list()
            consume_string(s=f'Items: {list_task.output}')

        with tempfile.TemporaryDirectory() as tempdir:
            package_path = os.path.join(tempdir, 'pipeline.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_pipeline, package_path=package_path
            )
            pipeline_spec = pipeline_spec_from_file(package_path)

        task = pipeline_spec.root.dag.tasks['consume-string']
        self.assertIn('produce-list', list(task.dependent_tasks))
        compiled_value = task.inputs.parameters[
            's'
        ].runtime_value.constant.string_value
        self.assertNotIn('{{channel:', compiled_value)
        self.assertEqual(
            compiled_value,
            "Items: {{$.inputs.parameters['pipelinechannel--produce-list-Output']}}",
        )

    def test_dict_str_int_type_in_fstring(self):

        @dsl.component
        def produce_dict() -> Dict[str, int]:
            return {'a': 1}

        @dsl.component
        def consume_string(s: str) -> str:
            return s

        @dsl.pipeline(name='pipeline-with-dict-str-int-in-fstring')
        def my_pipeline():
            dict_task = produce_dict()
            consume_string(s=f'Items: {dict_task.output}')

        with tempfile.TemporaryDirectory() as tempdir:
            package_path = os.path.join(tempdir, 'pipeline.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_pipeline, package_path=package_path
            )
            pipeline_spec = pipeline_spec_from_file(package_path)

        task = pipeline_spec.root.dag.tasks['consume-string']
        self.assertIn('produce-dict', list(task.dependent_tasks))
        compiled_value = task.inputs.parameters[
            's'
        ].runtime_value.constant.string_value
        self.assertNotIn('{{channel:', compiled_value)
        self.assertEqual(
            compiled_value,
            "Items: {{$.inputs.parameters['pipelinechannel--produce-dict-Output']}}",
        )

    def test_builtin_list_and_dict_types_in_fstring(self):

        @dsl.component
        def produce_builtin_list() -> list:
            return ['a', 'b']

        @dsl.component
        def produce_builtin_dict() -> dict:
            return {'a': 1}

        @dsl.component
        def consume_string(s: str) -> str:
            return s

        @dsl.pipeline(name='pipeline-with-builtin-list-dict-in-fstring')
        def my_pipeline():
            list_task = produce_builtin_list()
            dict_task = produce_builtin_dict()
            consume_string(
                s=f'List: {list_task.output}, Dict: {dict_task.output}'
            )

        with tempfile.TemporaryDirectory() as tempdir:
            package_path = os.path.join(tempdir, 'pipeline.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_pipeline, package_path=package_path
            )
            pipeline_spec = pipeline_spec_from_file(package_path)

        task = pipeline_spec.root.dag.tasks['consume-string']
        self.assertIn('produce-builtin-list', list(task.dependent_tasks))
        self.assertIn('produce-builtin-dict', list(task.dependent_tasks))
        compiled_value = task.inputs.parameters[
            's'
        ].runtime_value.constant.string_value
        self.assertNotIn('{{channel:', compiled_value)
        self.assertEqual(
            compiled_value,
            "List: {{$.inputs.parameters['pipelinechannel--produce-builtin-list-Output']}}, "
            "Dict: {{$.inputs.parameters['pipelinechannel--produce-builtin-dict-Output']}}",
        )

    def test_nested_list_dict_type_in_fstring(self):

        @dsl.component
        def produce_nested() -> List[Dict[str, int]]:
            return [{'a': 1}]

        @dsl.component
        def consume_string(s: str) -> str:
            return s

        @dsl.pipeline(name='pipeline-with-nested-type-in-fstring')
        def my_pipeline():
            nested_task = produce_nested()
            consume_string(s=f'Items: {nested_task.output}')

        with tempfile.TemporaryDirectory() as tempdir:
            package_path = os.path.join(tempdir, 'pipeline.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_pipeline, package_path=package_path
            )
            pipeline_spec = pipeline_spec_from_file(package_path)

        task = pipeline_spec.root.dag.tasks['consume-string']
        self.assertIn('produce-nested', list(task.dependent_tasks))
        compiled_value = task.inputs.parameters[
            's'
        ].runtime_value.constant.string_value
        self.assertNotIn('{{channel:', compiled_value)
        self.assertEqual(
            compiled_value,
            "Items: {{$.inputs.parameters['pipelinechannel--produce-nested-Output']}}",
        )

    def test_nullable_union_type_in_fstring(self):

        @dsl.component
        def produce_nullable() -> list[str | None]:
            return ['a', None]

        @dsl.component
        def consume_string(s: str) -> str:
            return s

        @dsl.pipeline(name='pipeline-with-nullable-union-in-fstring')
        def my_pipeline():
            nullable_task = produce_nullable()
            consume_string(s=f'Items: {nullable_task.output}')

        with tempfile.TemporaryDirectory() as tempdir:
            package_path = os.path.join(tempdir, 'pipeline.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_pipeline, package_path=package_path
            )
            pipeline_spec = pipeline_spec_from_file(package_path)

        task = pipeline_spec.root.dag.tasks['consume-string']
        self.assertIn('produce-nullable', list(task.dependent_tasks))
        compiled_value = task.inputs.parameters[
            's'
        ].runtime_value.constant.string_value
        self.assertNotIn('{{channel:', compiled_value)
        self.assertEqual(
            compiled_value,
            "Items: {{$.inputs.parameters['pipelinechannel--produce-nullable-Output']}}",
        )

    def test_literal_type_in_fstring(self):

        @dsl.component
        def produce_literal() -> List[Literal['a', 'b']]:
            return ['a']

        @dsl.component
        def consume_string(s: str) -> str:
            return s

        @dsl.pipeline(name='pipeline-with-literal-type-in-fstring')
        def my_pipeline():
            literal_task = produce_literal()
            consume_string(s=f'Items: {literal_task.output}')

        with tempfile.TemporaryDirectory() as tempdir:
            package_path = os.path.join(tempdir, 'pipeline.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_pipeline, package_path=package_path
            )
            pipeline_spec = pipeline_spec_from_file(package_path)

        task = pipeline_spec.root.dag.tasks['consume-string']
        self.assertIn('produce-literal', list(task.dependent_tasks))
        compiled_value = task.inputs.parameters[
            's'
        ].runtime_value.constant.string_value
        self.assertNotIn('{{channel:', compiled_value)
        self.assertEqual(
            compiled_value,
            "Items: {{$.inputs.parameters['pipelinechannel--produce-literal-Output']}}",
        )

    def test_mime_type_literal_with_slash_in_fstring(self):

        @dsl.component
        def produce_mime_types() -> List[
            Literal['text/plain', 'application/json']
        ]:
            return ['text/plain', 'application/json']

        @dsl.component
        def consume_string(s: str) -> str:
            return s

        @dsl.pipeline(name='pipeline-with-mime-type-literal-in-fstring')
        def my_pipeline():
            mime_task = produce_mime_types()
            consume_string(s=f'Items: {mime_task.output}')

        with tempfile.TemporaryDirectory() as tempdir:
            package_path = os.path.join(tempdir, 'pipeline.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_pipeline, package_path=package_path
            )
            pipeline_spec = pipeline_spec_from_file(package_path)

        task = pipeline_spec.root.dag.tasks['consume-string']
        self.assertIn('produce-mime-types', list(task.dependent_tasks))
        compiled_value = task.inputs.parameters[
            's'
        ].runtime_value.constant.string_value
        self.assertNotIn('{{channel:', compiled_value)
        self.assertEqual(
            compiled_value,
            "Items: {{$.inputs.parameters['pipelinechannel--produce-mime-types-Output']}}",
        )

    def test_literal_containing_placeholder_terminator_in_fstring(self):

        @dsl.component
        def produce_delimiter() -> List[Literal[';}}']]:
            return [';}}']

        @dsl.component
        def consume_string(s: str) -> str:
            return s

        @dsl.pipeline(name='pipeline-with-delimiter-literal-in-fstring')
        def my_pipeline():
            delimiter_task = produce_delimiter()
            consume_string(s=f'Items: {delimiter_task.output}')

        with tempfile.TemporaryDirectory() as tempdir:
            package_path = os.path.join(tempdir, 'pipeline.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_pipeline, package_path=package_path
            )
            pipeline_spec = pipeline_spec_from_file(package_path)

        task = pipeline_spec.root.dag.tasks['consume-string']
        self.assertIn('produce-delimiter', list(task.dependent_tasks))
        compiled_value = task.inputs.parameters[
            's'
        ].runtime_value.constant.string_value
        self.assertNotIn('{{channel:', compiled_value)
        self.assertNotIn(';}}', compiled_value)
        self.assertEqual(
            compiled_value,
            "Items: {{$.inputs.parameters['pipelinechannel--produce-delimiter-Output']}}",
        )

    def test_adjacent_placeholders_with_delimiter_literal_in_fstring(self):

        @dsl.component
        def produce_delimiter() -> List[Literal[';}}']]:
            return [';}}']

        @dsl.component
        def produce_plain() -> str:
            return 'x'

        @dsl.component
        def consume_string(s: str) -> str:
            return s

        @dsl.pipeline(name='pipeline-with-adjacent-placeholders')
        def my_pipeline():
            delimiter_task = produce_delimiter()
            plain_task = produce_plain()
            consume_string(
                s=f'A: {delimiter_task.output} B: {plain_task.output}'
            )

        with tempfile.TemporaryDirectory() as tempdir:
            package_path = os.path.join(tempdir, 'pipeline.yaml')
            compiler.Compiler().compile(
                pipeline_func=my_pipeline, package_path=package_path
            )
            pipeline_spec = pipeline_spec_from_file(package_path)

        task = pipeline_spec.root.dag.tasks['consume-string']
        self.assertCountEqual(
            list(task.dependent_tasks), ['produce-delimiter', 'produce-plain']
        )
        compiled_value = task.inputs.parameters[
            's'
        ].runtime_value.constant.string_value
        self.assertNotIn(';}}', compiled_value)
        self.assertEqual(
            compiled_value,
            "A: {{$.inputs.parameters['pipelinechannel--produce-delimiter-Output']}} B: {{$.inputs.parameters['pipelinechannel--produce-plain-Output']}}",
        )


class TestPythonicArtifactAuthoring(unittest.TestCase):
    # python component
    def test_pythonic_input_artifact(self):

        @dsl.component
        def pythonic_style(in_artifact: Artifact):
            print(in_artifact)

        self.assertEqual(
            pythonic_style.pipeline_spec.components['comp-pythonic-style']
            .input_definitions.artifacts['in_artifact']
            .artifact_type.schema_title,
            'system.Artifact',
        )

        self.assertFalse(
            pythonic_style.pipeline_spec.components[
                'comp-pythonic-style'
            ].input_definitions.parameters
        )

        @dsl.component
        def standard_style(in_artifact: Input[Artifact]):
            print(in_artifact)

        self.assertEqual(
            pythonic_style.pipeline_spec.components['comp-pythonic-style']
            .input_definitions.artifacts['in_artifact']
            .artifact_type.schema_title,
            standard_style.pipeline_spec.components['comp-standard-style']
            .input_definitions.artifacts['in_artifact']
            .artifact_type.schema_title,
        )

    def test_pythonic_input_artifact_optional(self):

        @dsl.component
        def pythonic_style(in_artifact: Optional[Artifact] = None):
            print(in_artifact)

        self.assertEqual(
            pythonic_style.pipeline_spec.components['comp-pythonic-style']
            .input_definitions.artifacts['in_artifact']
            .artifact_type.schema_title,
            'system.Artifact',
        )

        self.assertFalse(
            pythonic_style.pipeline_spec.components[
                'comp-pythonic-style'
            ].input_definitions.parameters
        )

        @dsl.component
        def standard_style(in_artifact: Optional[Input[Artifact]] = None):
            print(in_artifact)

        self.assertEqual(
            pythonic_style.pipeline_spec.components['comp-pythonic-style']
            .input_definitions.artifacts['in_artifact']
            .artifact_type.schema_title,
            standard_style.pipeline_spec.components['comp-standard-style']
            .input_definitions.artifacts['in_artifact']
            .artifact_type.schema_title,
        )

    def test_pythonic_input_list_of_artifacts(self):

        @dsl.component
        def pythonic_style(in_artifact: List[Artifact]):
            print(in_artifact)

        self.assertEqual(
            pythonic_style.pipeline_spec.components['comp-pythonic-style']
            .input_definitions.artifacts['in_artifact']
            .artifact_type.schema_title,
            'system.Artifact',
        )
        self.assertTrue(
            pythonic_style.pipeline_spec.components['comp-pythonic-style']
            .input_definitions.artifacts['in_artifact']
            .is_artifact_list
        )

        self.assertFalse(
            pythonic_style.pipeline_spec.components[
                'comp-pythonic-style'
            ].input_definitions.parameters
        )

        @dsl.component
        def standard_style(in_artifact: Input[List[Artifact]]):
            print(in_artifact)

        self.assertEqual(
            pythonic_style.pipeline_spec.components['comp-pythonic-style']
            .input_definitions.artifacts['in_artifact']
            .artifact_type.schema_title,
            standard_style.pipeline_spec.components['comp-standard-style']
            .input_definitions.artifacts['in_artifact']
            .artifact_type.schema_title,
        )

    def test_pythonic_input_list_of_artifacts_optional(self):

        @dsl.component
        def pythonic_style(in_artifact: Optional[List[Artifact]] = None):
            print(in_artifact)

        self.assertEqual(
            pythonic_style.pipeline_spec.components['comp-pythonic-style']
            .input_definitions.artifacts['in_artifact']
            .artifact_type.schema_title,
            'system.Artifact',
        )
        self.assertTrue(
            pythonic_style.pipeline_spec.components['comp-pythonic-style']
            .input_definitions.artifacts['in_artifact']
            .is_artifact_list
        )

        self.assertFalse(
            pythonic_style.pipeline_spec.components[
                'comp-pythonic-style'
            ].input_definitions.parameters
        )

        @dsl.component
        def standard_style(in_artifact: Optional[Input[List[Artifact]]] = None):
            print(in_artifact)

        self.assertEqual(
            pythonic_style.pipeline_spec.components['comp-pythonic-style']
            .input_definitions.artifacts['in_artifact']
            .artifact_type.schema_title,
            standard_style.pipeline_spec.components['comp-standard-style']
            .input_definitions.artifacts['in_artifact']
            .artifact_type.schema_title,
        )

    def test_pythonic_output_artifact(self):

        @dsl.component
        def pythonic_style() -> Artifact:
            return Artifact(uri='gs://my_bucket/foo')

        self.assertEqual(
            pythonic_style.pipeline_spec.components['comp-pythonic-style']
            .output_definitions.artifacts['Output']
            .artifact_type.schema_title,
            'system.Artifact',
        )

        self.assertFalse(
            pythonic_style.pipeline_spec.components[
                'comp-pythonic-style'
            ].output_definitions.parameters
        )

        @dsl.component
        def standard_style(named_output: Output[Artifact]):
            return Artifact(uri='gs://my_bucket/foo')

        self.assertEqual(
            pythonic_style.pipeline_spec.components['comp-pythonic-style']
            .output_definitions.artifacts['Output']
            .artifact_type.schema_title,
            standard_style.pipeline_spec.components['comp-standard-style']
            .output_definitions.artifacts['named_output']
            .artifact_type.schema_title,
        )

    def test_pythonic_output_artifact_multiple_returns(self):

        @dsl.component
        def pythonic_style() -> NamedTuple('outputs', a=Artifact, d=Dataset):
            a = Artifact(uri='gs://my_bucket/foo/artifact')
            d = Artifact(uri='gs://my_bucket/foo/dataset')
            outputs = NamedTuple('outputs', a=Artifact, d=Dataset)
            return outputs(a=a, d=d)

        self.assertEqual(
            pythonic_style.pipeline_spec.components['comp-pythonic-style']
            .output_definitions.artifacts['a']
            .artifact_type.schema_title,
            'system.Artifact',
        )
        self.assertEqual(
            pythonic_style.pipeline_spec.components['comp-pythonic-style']
            .output_definitions.artifacts['d']
            .artifact_type.schema_title,
            'system.Dataset',
        )

        self.assertFalse(
            pythonic_style.pipeline_spec.components[
                'comp-pythonic-style'
            ].output_definitions.parameters
        )

        @dsl.component
        def standard_style(a: Output[Artifact], d: Output[Dataset]):
            a.uri = 'gs://my_bucket/foo/artifact'
            d.uri = 'gs://my_bucket/foo/dataset'

        self.assertEqual(
            pythonic_style.pipeline_spec.components['comp-pythonic-style']
            .output_definitions.artifacts['a']
            .artifact_type.schema_title,
            standard_style.pipeline_spec.components['comp-standard-style']
            .output_definitions.artifacts['a']
            .artifact_type.schema_title,
        )

        self.assertEqual(
            pythonic_style.pipeline_spec.components['comp-pythonic-style']
            .output_definitions.artifacts['d']
            .artifact_type.schema_title,
            standard_style.pipeline_spec.components['comp-standard-style']
            .output_definitions.artifacts['d']
            .artifact_type.schema_title,
        )

    def test_pythonic_output_list_artifacts(self):

        with self.assertRaisesRegex(
            ValueError,
            r"Output lists of artifacts are only supported for pipelines\. Got output list of artifacts for output parameter 'Output' of component 'pythonic-style'\.",
        ):

            @dsl.component
            def pythonic_style() -> List[Artifact]:
                pass

    def test_mixed_component_authoring_styles(self):
        # can be permitted, since the expected behavior is unambiguous

        # in traditional; out pythonic
        @dsl.component
        def back_compat_style(in_artifact: Input[Artifact]) -> Artifact:
            print(in_artifact)
            return Artifact(uri='gs://my_bucket/foo')

        self.assertTrue(back_compat_style.pipeline_spec)

        # out traditional; in pythonic
        @dsl.component
        def mixed_style(in_artifact: Artifact, out_artifact: Output[Artifact]):
            print(in_artifact)
            out_artifact.uri = 'gs://my_bucket/foo'

        self.assertTrue(mixed_style.pipeline_spec)

    # pipeline
    def test_pipeline_input_artifact(self):

        @dsl.component
        def pythonic_style(in_artifact: Artifact):
            print(in_artifact)

        @dsl.pipeline
        def my_pipeline(in_artifact: Artifact):
            pythonic_style(in_artifact=in_artifact)

        self.assertEqual(
            my_pipeline.pipeline_spec.root.input_definitions.artifacts[
                'in_artifact'
            ].artifact_type.schema_title,
            'system.Artifact',
        )

        self.assertFalse(
            my_pipeline.pipeline_spec.root.input_definitions.parameters
        )

    def test_pipeline_input_artifact_optional(self):

        @dsl.component
        def pythonic_style(in_artifact: Optional[Artifact] = None):
            print(in_artifact)

        @dsl.pipeline
        def my_pipeline(in_artifact: Optional[Artifact] = None):
            pythonic_style(in_artifact=in_artifact)

        self.assertEqual(
            my_pipeline.pipeline_spec.root.input_definitions.artifacts[
                'in_artifact'
            ].artifact_type.schema_title,
            'system.Artifact',
        )

        self.assertFalse(
            my_pipeline.pipeline_spec.root.input_definitions.parameters
        )

    def test_pipeline_input_list_of_artifacts(self):

        @dsl.component
        def pythonic_style(in_artifact: List[Artifact]):
            print(in_artifact)

        @dsl.pipeline
        def my_pipeline(in_artifact: List[Artifact]):
            pythonic_style(in_artifact=in_artifact)

        self.assertEqual(
            my_pipeline.pipeline_spec.root.input_definitions.artifacts[
                'in_artifact'
            ].artifact_type.schema_title,
            'system.Artifact',
        )
        self.assertTrue(
            my_pipeline.pipeline_spec.root.input_definitions.artifacts[
                'in_artifact'
            ].is_artifact_list
        )

        self.assertFalse(
            my_pipeline.pipeline_spec.root.input_definitions.parameters
        )

    def test_pipeline_input_list_of_artifacts_optional(self):

        @dsl.component
        def pythonic_style(in_artifact: Optional[List[Artifact]] = None):
            print(in_artifact)

        @dsl.pipeline
        def my_pipeline(in_artifact: Optional[List[Artifact]] = None):
            pythonic_style(in_artifact=in_artifact)

        self.assertEqual(
            my_pipeline.pipeline_spec.root.input_definitions.artifacts[
                'in_artifact'
            ].artifact_type.schema_title,
            'system.Artifact',
        )

        self.assertFalse(
            my_pipeline.pipeline_spec.root.input_definitions.parameters
        )

    def test_pipeline_output_artifact(self):

        @dsl.component
        def pythonic_style() -> Artifact:
            return Artifact(uri='gs://my_bucket/foo')

        @dsl.pipeline
        def my_pipeline() -> Artifact:
            return pythonic_style().output

        self.assertEqual(
            my_pipeline.pipeline_spec.root.output_definitions.artifacts[
                'Output'
            ].artifact_type.schema_title,
            'system.Artifact',
        )

        self.assertFalse(
            my_pipeline.pipeline_spec.root.output_definitions.parameters
        )

    def test_pipeline_output_list_of_artifacts(self):

        @dsl.component
        def noop() -> Artifact:
            # write artifact
            return Artifact(uri='gs://my_bucket/foo/bar')

        @dsl.pipeline
        def my_pipeline() -> List[Artifact]:
            with dsl.ParallelFor([1, 2, 3]):
                t = noop()

            return dsl.Collected(t.output)

        self.assertEqual(
            my_pipeline.pipeline_spec.root.output_definitions.artifacts[
                'Output'
            ].artifact_type.schema_title,
            'system.Artifact',
        )
        self.assertTrue(
            my_pipeline.pipeline_spec.root.output_definitions.artifacts[
                'Output'
            ].is_artifact_list
        )

        self.assertFalse(
            my_pipeline.pipeline_spec.root.output_definitions.parameters
        )

    # container
    def test_container_input_artifact(self):
        with self.assertRaisesRegex(
            TypeError,
            r"Container Components must wrap input and output artifact annotations with Input/Output type markers \(Input\[<artifact>\] or Output\[<artifact>\]\)\. Got function input 'in_artifact' with annotation <class 'kfp\.dsl\.types\.artifact_types\.Artifact'>\.",
        ):

            @dsl.container_component
            def comp(in_artifact: Artifact):
                return dsl.ContainerSpec(image='alpine', command=['pwd'])

    def test_container_input_artifact_optional(self):
        with self.assertRaisesRegex(
            TypeError,
            r"Container Components must wrap input and output artifact annotations with Input/Output type markers \(Input\[<artifact>\] or Output\[<artifact>\]\)\. Got function input 'in_artifact' with annotation <class 'kfp\.dsl\.types\.artifact_types\.Artifact'>\.",
        ):

            @dsl.container_component
            def comp(in_artifact: Optional[Artifact] = None):
                return dsl.ContainerSpec(image='alpine', command=['pwd'])

    def test_container_input_list_of_artifacts(self):
        with self.assertRaisesRegex(
            TypeError,
            r"Container Components must wrap input and output artifact annotations with Input/Output type markers \(Input\[<artifact>\] or Output\[<artifact>\]\)\. Got function input 'in_artifact' with annotation typing\.List\[kfp\.dsl\.types\.artifact_types\.Artifact\]\.",
        ):

            @dsl.container_component
            def comp(in_artifact: List[Artifact]):
                return dsl.ContainerSpec(image='alpine', command=['pwd'])

    def test_container_input_list_of_artifacts_optional(self):
        with self.assertRaisesRegex(
            TypeError,
            r"Container Components must wrap input and output artifact annotations with Input/Output type markers \(Input\[<artifact>\] or Output\[<artifact>\]\)\. Got function input 'in_artifact' with annotation typing\.List\[kfp\.dsl\.types\.artifact_types\.Artifact\]\.",
        ):

            @dsl.container_component
            def comp(in_artifact: Optional[List[Artifact]] = None):
                return dsl.ContainerSpec(image='alpine', command=['pwd'])

    def test_container_output_artifact(self):
        with self.assertRaisesRegex(
            TypeError,
            r'Return annotation should be either ContainerSpec or omitted for container components\.',
        ):

            @dsl.container_component
            def comp() -> Artifact:
                return dsl.ContainerSpec(image='alpine', command=['pwd'])

    def test_container_output_list_of_artifact(self):
        with self.assertRaisesRegex(
            TypeError,
            r'Return annotation should be either ContainerSpec or omitted for container components\.',
        ):

            @dsl.container_component
            def comp() -> List[Artifact]:
                return dsl.ContainerSpec(image='alpine', command=['pwd'])


class TestPipelineSpecAttributeUniqueError(unittest.TestCase):
    def test_compiles(self):
        # in a previous version of the KFP SDK there was an error when:
        # - a component has a dsl.OutputPath parameter
        # - the pipeline has an existing component by a different name
        # - the user calls component.pipeline_spec inside their pipeline definition
        # this was resolved coincidentally in
        # https://github.com/kubeflow/pipelines/pull/10067, so test that it
        # doesn't come back

        @dsl.container_component
        def existing_comp():
            return dsl.ContainerSpec(
                image='alpine', command=['echo'], args=['foo']
            )

        @dsl.container_component
        def issue_comp(v: dsl.OutputPath(str)):
            return dsl.ContainerSpec(image='alpine', command=['echo'], args=[v])

        @dsl.pipeline
        def my_pipeline():
            existing_comp()
            issue_comp.pipeline_spec

        # should compile without error
        self.assertTrue(my_pipeline.pipeline_spec)


class TestConditionNonFiniteFloat(parameterized.TestCase):
    @parameterized.parameters(
        ('nan', float('nan')),
        ('inf', float('inf')),
        ('neg_inf', float('-inf')),
    )
    def test_non_finite_float_in_condition_raises(self, _, value):

        @dsl.component
        def echo(item: str) -> str:
            return item

        with self.assertRaisesRegex(
            ValueError,
            r'Non-finite float values \(nan, inf\) are not supported',
        ):

            @dsl.pipeline(name='p')
            def pipe(x: float = 1.0):
                with dsl.If(x == value):
                    echo(item='hit')

    def test_non_finite_float_on_left_or_other_operators_raises(self):

        @dsl.component
        def echo(item: str) -> str:
            return item

        for make_condition in (
            lambda x: float('nan') == x,
            lambda x: x != float('nan'),
            lambda x: x > float('inf'),
        ):
            with self.assertRaisesRegex(ValueError, 'Non-finite float values'):

                @dsl.pipeline(name='p')
                def pipe(x: float = 1.0):
                    with dsl.If(make_condition(x)):
                        echo(item='hit')

    def test_finite_float_in_condition_still_compiles(self):

        @dsl.component
        def echo(item: str) -> str:
            return item

        @dsl.pipeline(name='p')
        def pipe(x: float = 1.0):
            with dsl.If(x == 1.5):
                echo(item='hit')

        with tempfile.TemporaryDirectory() as tmpdir:
            compiler.Compiler().compile(pipe, os.path.join(tmpdir, 'p.yaml'))


class TestContainerParameterOverrides(parameterized.TestCase):
    """Check compiler overrides against the declared container type."""

    class ListSubclass(list):
        """Exercise list subclasses alongside OrderedDict."""

    class Color(str, enum.Enum):
        """A string subclass accepted by the protobuf serializer."""

        RED = 'red'

    def setUp(self) -> None:
        super().setUp()

        @dsl.component(base_image='python:3.11')
        def consume(items: list, config: dict) -> None:
            print(items, config)

        @dsl.pipeline
        def process(items: list, config: dict) -> None:
            consume(items=items, config=config)

        assert isinstance(process, graph_component.GraphComponent)
        self.pipeline = process

    def test_component_default_error_names_component_input(self) -> None:
        @dsl.container_component
        def consume(items: list = [{'red'}]):
            return dsl.ContainerSpec(image='alpine', command=['echo', items])

        with self.assertRaisesRegex(
            ValueError, "Component input 'items': Value must be"
        ):

            @dsl.pipeline
            def process():
                consume()

    def test_signature_default_checked_unless_overridden(self) -> None:
        @dsl.pipeline
        def with_default(items: list = {}):  # type: ignore[assignment]
            self.pipeline(items=items, config={})

        with tempfile.TemporaryDirectory() as tmpdir:
            path = os.path.join(tmpdir, 'pipeline.yaml')
            for parameters in (None, {'items': None}):
                with (
                    self.subTest(parameters=parameters),
                    self.assertRaisesRegex(
                        type_utils.InconsistentTypeException,
                        "Pipeline parameter 'items': got STRUCT, expected LIST",
                    ),
                ):
                    compiler.Compiler().compile(
                        with_default, path, pipeline_parameters=parameters
                    )
                self.assertFalse(os.path.exists(path))

            compiler.Compiler().compile(
                with_default, path, pipeline_parameters={'items': []}
            )
            inputs = components.load_component_from_file(
                path
            ).component_spec.inputs
            assert inputs is not None
            self.assertEqual(inputs['items'].default, [])

    def test_signature_default_warns_at_caller(self) -> None:
        @dsl.pipeline
        def with_default(config: dict = []):  # type: ignore[assignment]
            self.pipeline(items=[], config=config)

        with tempfile.TemporaryDirectory() as tmpdir:
            path = os.path.join(tmpdir, 'pipeline.yaml')
            with self.assertWarnsRegex(
                type_utils.InconsistentTypeWarning,
                "Pipeline parameter 'config': got LIST, expected STRUCT",
            ) as warning:
                compiler.Compiler().compile(
                    with_default, path, type_check=False
                )
            self.assertEqual(warning.filename, __file__)
            self.assertTrue(os.path.exists(path))

    @parameterized.parameters(
        ('items', [{'red'}]),
        ('config', {'colors': [('red',)]}),
    )
    def test_nested_serialization_error_names_parameter(
        self, name: str, value: object
    ) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            path = os.path.join(tmpdir, 'pipeline.yaml')
            for enabled in (True, False):
                with (
                    self.subTest(type_check=enabled),
                    self.assertRaisesRegex(
                        ValueError,
                        f"Pipeline parameter '{name}': Value must be",
                    ),
                ):
                    compiler.Compiler().compile(
                        self.pipeline,
                        path,
                        pipeline_parameters={name: value},
                        type_check=enabled,
                    )
                self.assertFalse(os.path.exists(path))

    def test_override_uses_call_local_type_check(self) -> None:
        # Simulate another compile changing the shared flag before validation.
        other_mode = type_utils.TypeCheckManager(enable=False)
        with (
            mock.patch.object(
                type_utils, 'TypeCheckManager', return_value=other_mode
            ),
            tempfile.TemporaryDirectory() as tmpdir,
        ):
            with self.assertRaises(type_utils.InconsistentTypeException):
                compiler.Compiler().compile(
                    self.pipeline,
                    os.path.join(tmpdir, 'pipeline.yaml'),
                    pipeline_parameters={'items': {}},
                    type_check=True,
                )

    @parameterized.parameters(
        ('items', {'color': 'red'}, 'STRUCT', 'LIST'),
        ('config', ['red'], 'LIST', 'STRUCT'),
        ('items', collections.OrderedDict(color='red'), 'STRUCT', 'LIST'),
        ('config', ListSubclass(['red']), 'LIST', 'STRUCT'),
        ('items', Color.RED, 'STRING', 'LIST'),
        ('config', True, 'BOOLEAN', 'STRUCT'),
        ('items', {}, 'STRUCT', 'LIST'),
        ('config', [], 'LIST', 'STRUCT'),
        ('items', ('red',), 'tuple', 'LIST'),
        ('config', (), 'tuple', 'STRUCT'),
        ('items', {'red'}, 'set', 'LIST'),
        ('config', set(), 'set', 'STRUCT'),
    )
    def test_rejects_mismatched_override(
        self,
        name: str,
        value: object,
        actual: str,
        expected: str,
    ) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            path = os.path.join(tmpdir, 'pipeline.yaml')
            with self.assertRaisesRegex(
                type_utils.InconsistentTypeException,
                f"Pipeline parameter '{name}': got {actual}, expected {expected}",
            ):
                compiler.Compiler().compile(
                    self.pipeline, path, pipeline_parameters={name: value}
                )
            self.assertFalse(os.path.exists(path))

    @parameterized.parameters(
        ('items', ('red',), 'LIST'),
        ('config', ('red',), 'STRUCT'),
        ('items', {'red'}, 'LIST'),
        ('config', set(), 'STRUCT'),
    )
    def test_unsupported_override_warns_before_serialization_fails(
        self, name: str, value: object, expected: str
    ) -> None:
        actual = type(value).__name__
        with tempfile.TemporaryDirectory() as tmpdir:
            path = os.path.join(tmpdir, 'pipeline.yaml')
            with (
                self.assertWarnsRegex(
                    type_utils.InconsistentTypeWarning,
                    f"Pipeline parameter '{name}': got {actual}, expected {expected}",
                ) as warning,
                self.assertRaisesRegex(ValueError, f'Value must be .*{actual}'),
            ):
                compiler.Compiler().compile(
                    self.pipeline,
                    path,
                    pipeline_parameters={name: value},
                    type_check=False,
                )
            self.assertEqual(warning.filename, __file__)
            self.assertFalse(os.path.exists(path))

    @parameterized.parameters(
        ('items', {'color': 'red'}, 'LIST'),
        ('config', ['red'], 'STRUCT'),
        ('items', collections.OrderedDict(color='red'), 'LIST'),
        ('config', ListSubclass(['red']), 'STRUCT'),
        ('items', Color.RED, 'LIST'),
        ('config', Color.RED, 'STRUCT'),
    )
    def test_warns_and_compiles_without_type_check(
        self, name: str, value: type_utils.PARAMETER_TYPES, expected: str
    ) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            path = os.path.join(tmpdir, 'pipeline.yaml')
            with self.assertWarnsRegex(
                type_utils.InconsistentTypeWarning, f'{name}.*{expected}'
            ) as warning:
                compiler.Compiler().compile(
                    self.pipeline,
                    path,
                    pipeline_parameters={name: value},
                    type_check=False,
                )
            self.assertEqual(warning.filename, __file__)
            loaded = components.load_component_from_file(path)
            inputs = loaded.component_spec.inputs
            assert inputs is not None
            self.assertEqual(inputs[name].default, value)

    @parameterized.parameters(
        ([], {}),
        (ListSubclass([{}]), collections.OrderedDict(items=[])),
        ([{}], {'items': []}),
        ([{'colors': ['red']}, {}], {'groups': [{'items': []}]}),
    )
    def test_valid_overrides_round_trip(
        self, items: list, config: dict
    ) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            path = os.path.join(tmpdir, 'pipeline.yaml')
            compiler.Compiler().compile(
                self.pipeline,
                path,
                pipeline_parameters={'items': items, 'config': config},
            )
            loaded = components.load_component_from_file(path)
            inputs = loaded.component_spec.inputs
            assert inputs is not None
            self.assertEqual(inputs['items'].default, items)
            self.assertEqual(inputs['config'].default, config)


class TestLiteralCompilerOverrideValidation(unittest.TestCase):
    """Regression tests for P5: compiler parameter overrides validation against Literal constraints."""

    def test_valid_literal_override_succeeds(self):
        """Compiler.compile with valid pipeline_parameters should succeed for Literal inputs."""

        @dsl.component
        def pick(choice: Literal['a', 'b', 'c'] = 'a') -> str:
            return choice

        with tempfile.TemporaryDirectory() as tmpdir:
            output_path = os.path.join(tmpdir, 'pipeline.yaml')

            # Should not raise error
            compiler.Compiler().compile(
                pipeline_func=pick,
                package_path=output_path,
                pipeline_parameters={'choice': 'b'},  # Valid literal value
            )

            # Verify the override was applied
            with open(output_path) as f:
                spec = yaml.safe_load(f)
            default_value = spec['root']['inputDefinitions']['parameters'][
                'choice'
            ]['defaultValue']
            self.assertEqual('b', default_value)

    def test_invalid_literal_override_raises_error(self):
        """Compiler.compile with invalid pipeline_parameters should raise ValueError for Literal inputs."""

        @dsl.component
        def pick(choice: Literal['a', 'b', 'c'] = 'a') -> str:
            return choice

        with tempfile.TemporaryDirectory() as tmpdir:
            output_path = os.path.join(tmpdir, 'pipeline.yaml')

            # Should raise ValueError
            with self.assertRaisesRegex(
                ValueError,
                r"Pipeline parameter 'choice' value 'invalid' is not one of the allowed Literal values \['a', 'b', 'c'\]",
            ):
                compiler.Compiler().compile(
                    pipeline_func=pick,
                    package_path=output_path,
                    pipeline_parameters={
                        'choice': 'invalid'
                    },  # Invalid literal value
                )

    def test_integer_literal_override_validation(self):
        """Compiler parameter overrides should validate integer Literal values correctly."""

        @dsl.component
        def pick(level: Literal[1, 2, 3] = 1) -> int:
            return level

        with tempfile.TemporaryDirectory() as tmpdir:
            output_path = os.path.join(tmpdir, 'pipeline.yaml')

            # Valid override should succeed
            compiler.Compiler().compile(
                pipeline_func=pick,
                package_path=output_path,
                pipeline_parameters={'level': 2},
            )

            # Invalid override should fail
            with self.assertRaisesRegex(
                ValueError,
                r"Pipeline parameter 'level' value 4 is not one of the allowed Literal values \[1, 2, 3\]",
            ):
                compiler.Compiler().compile(
                    pipeline_func=pick,
                    package_path=output_path,
                    pipeline_parameters={'level': 4},
                )

    def test_bool_default_for_numeric_literal_raises(self):
        for default in (True, False):
            with self.subTest(default=default):
                with self.assertRaisesRegex(
                    ValueError,
                    rf'Default value {default} is not one of the allowed '
                    r'values \[0, 1\]',
                ):

                    @dsl.component
                    def pick(level: Literal[0, 1] = default) -> int:
                        return level

    def test_bool_override_for_numeric_literal_raises(self):
        @dsl.component
        def pick(level: Literal[0, 1] = 0) -> int:
            return level

        with tempfile.TemporaryDirectory() as tmpdir:
            output_path = os.path.join(tmpdir, 'pipeline.yaml')
            for value in (True, False):
                with self.subTest(value=value):
                    with self.assertRaisesRegex(
                        ValueError,
                        rf"Pipeline parameter 'level' value {value} is not "
                        r'one of the allowed Literal values \[0, 1\]',
                    ):
                        compiler.Compiler().compile(
                            pipeline_func=pick,
                            package_path=output_path,
                            pipeline_parameters={'level': value},
                        )
            # The numeric values themselves are still accepted.
            for value in (0, 1):
                compiler.Compiler().compile(
                    pipeline_func=pick,
                    package_path=output_path,
                    pipeline_parameters={'level': value},
                )

    def test_none_override_for_optional_literal_is_allowed(self):
        @dsl.component
        def pick(choice: Optional[Literal['a', 'b']] = None) -> str:
            return str(choice)

        with tempfile.TemporaryDirectory() as tmpdir:
            compiler.Compiler().compile(
                pipeline_func=pick,
                package_path=os.path.join(tmpdir, 'pipeline.yaml'),
                pipeline_parameters={'choice': None},
            )


if __name__ == '__main__':
    unittest.main()
