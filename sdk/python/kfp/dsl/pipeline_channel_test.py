# Copyright 2021 The Kubeflow Authors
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
"""Tests for kfp.dsl.pipeline_channel."""

import operator
import os
import subprocess
import sys
import tempfile
import unittest
from typing import List

from absl.testing import parameterized
from google.protobuf import json_format

from kfp import dsl
from kfp.dsl import Artifact, Dataset, Output, pipeline_channel


class PipelineChannelTest(parameterized.TestCase):
    def test_instantiate_pipline_channel(self):
        with self.assertRaisesRegex(
            TypeError, "Can't instantiate abstract class PipelineChannel"
        ):
            p = pipeline_channel.PipelineChannel(
                name='channel',
                channel_type='String',
            )

    def test_invalid_name(self):
        with self.assertRaisesRegex(
            ValueError,
            'Only letters, numbers, spaces, "_", and "-" are allowed in the '
            'name. Must begin with a letter. Got name: 123_abc',
        ):
            p = pipeline_channel.create_pipeline_channel(
                name='123_abc',
                channel_type='String',
            )

    def test_task_name_and_value_both_set(self):
        with self.assertRaisesRegex(
            ValueError, 'task_name and value cannot be both set.'
        ):
            p = pipeline_channel.create_pipeline_channel(
                name='abc',
                channel_type='Integer',
                task_name='task1',
                value=123,
            )

    @parameterized.parameters(
        ('Integer', 0),
        ('Boolean', False),
        ('String', ''),
    )
    def test_task_name_and_falsey_value_both_set(self, channel_type, value):
        with self.assertRaisesRegex(
            ValueError, 'task_name and value cannot be both set.'
        ):
            pipeline_channel.PipelineParameterChannel(
                name='channel',
                channel_type=channel_type,
                task_name='task',
                value=value,
            )

    @parameterized.parameters(
        ('Integer', 0),
        ('Boolean', False),
        ('String', ''),
    )
    def test_falsey_value_without_task_name_is_valid(self, channel_type, value):
        channel = pipeline_channel.PipelineParameterChannel(
            name='channel',
            channel_type=channel_type,
            value=value,
        )
        self.assertEqual(channel.value, value)
        self.assertIsNone(channel.task_name)

    def test_task_name_without_value_is_valid(self):
        channel = pipeline_channel.PipelineParameterChannel(
            name='channel',
            channel_type='String',
            task_name='task',
        )
        self.assertEqual(channel.task_name, 'task')
        self.assertIsNone(channel.value)

    def test_empty_task_name_with_falsey_value_is_valid(self):
        channel = pipeline_channel.create_pipeline_channel(
            name='channel',
            channel_type='Integer',
            task_name='',
            value=0,
        )
        self.assertIsNone(channel.task_name)
        self.assertEqual(channel.value, 0)

    def test_invalid_type(self):
        with self.assertRaisesRegex(
            TypeError, 'Artifact is not a parameter type.'
        ):
            p = pipeline_channel.PipelineParameterChannel(
                name='channel1',
                channel_type='Artifact',
            )

        with self.assertRaisesRegex(
            TypeError, 'String is not an artifact type.'
        ):
            p = pipeline_channel.PipelineArtifactChannel(
                name='channel1',
                channel_type='String',
                task_name='task1',
                is_artifact_list=False,
            )

    def test_rejects_dict_channel_type(self):
        with self.assertRaisesRegex(TypeError, 'channel_type must be'):
            pipeline_channel.create_pipeline_channel(
                name='channel', channel_type={'Model': {}}
            )

    @parameterized.parameters(
        {
            'pipeline_channel': pipeline_channel.create_pipeline_channel(
                name='channel1',
                task_name='task1',
                channel_type='String',
            ),
            'str_repr': '{{channel:task=task1;name=channel1;type=String;}}',
        },
        {
            'pipeline_channel': pipeline_channel.create_pipeline_channel(
                name='channel2',
                channel_type='Integer',
            ),
            'str_repr': '{{channel:task=;name=channel2;type=Integer;}}',
        },
        {
            'pipeline_channel': pipeline_channel.create_pipeline_channel(
                name='channel3',
                channel_type='system.Model@0.0.1',
                task_name='task3',
            ),
            'str_repr': '{{channel:task=task3;name=channel3;type=system.Model@0.0.1;}}',
        },
        {
            'pipeline_channel': pipeline_channel.create_pipeline_channel(
                name='channel4',
                channel_type='Float',
                value=1.23,
            ),
            'str_repr': '{{channel:task=;name=channel4;type=Float;}}',
        },
        {
            'pipeline_channel': pipeline_channel.create_pipeline_channel(
                name='channel5',
                channel_type='system.Artifact@0.0.1',
                task_name='task5',
            ),
            'str_repr': '{{channel:task=task5;name=channel5;type=system.Artifact@0.0.1;}}',
        },
    )
    def test_str_repr(self, pipeline_channel, str_repr):
        self.assertEqual(str_repr, str(pipeline_channel))

    def test_extract_pipeline_channels(self):
        p1 = pipeline_channel.create_pipeline_channel(
            name='channel1',
            channel_type='String',
            value='abc',
        )
        p2 = pipeline_channel.create_pipeline_channel(
            name='channel2',
            channel_type='system.Dataset@0.0.1',
            task_name='task2',
        )
        p3 = pipeline_channel.create_pipeline_channel(
            name='channel3',
            channel_type='system.Model@0.0.1',
            task_name='task3',
        )
        stuff_chars = ' between '
        payload = str(p1) + stuff_chars + str(p2) + stuff_chars + str(p3)
        params = pipeline_channel.extract_pipeline_channels_from_string(payload)
        self.assertListEqual([p1, p2, p3], params)

        # Expecting the extract_pipelineparam_from_any to dedup pipeline channels
        # among all the payloads.
        payload = [
            str(p1) + stuff_chars + str(p2),
            str(p2) + stuff_chars + str(p3),
        ]
        params = pipeline_channel.extract_pipeline_channels_from_any(payload)
        self.assertListEqual([p1, p2, p3], params)

    def test_extract_pipeline_channels_with_complex_channel_types(self):
        # regression test: channel types containing '.', '@', '[', ']'
        # (e.g. typing.List[str] or system.Dataset@0.0.1) were previously
        # silently dropped by _PIPELINE_CHANNEL_PLACEHOLDER_REGEX.
        p1 = pipeline_channel.create_pipeline_channel(
            name='channel1',
            channel_type='typing.List[str]',
            task_name='task1',
        )
        p2 = pipeline_channel.create_pipeline_channel(
            name='channel2',
            channel_type='system.Dataset@0.0.1',
            task_name='task2',
        )
        # regression test: channel types containing '/' (e.g. MIME-type
        # Literal values such as Literal['text/plain']) were previously
        # dropped by the character-whitelist regex.
        p3 = pipeline_channel.create_pipeline_channel(
            name='channel3',
            channel_type="typing.List[typing.Literal['text/plain', 'application/json']]",
            task_name='task3',
        )
        stuff_chars = ' between '
        payload = str(p1) + stuff_chars + str(p2) + stuff_chars + str(p3)
        params = pipeline_channel.extract_pipeline_channels_from_string(payload)
        self.assertListEqual([p1, p2, p3], params)

    @parameterized.parameters(
        "typing.List[typing.Literal[';}}']]",
        "typing.List[typing.Literal['%3B']]",
        "typing.List[typing.Literal['100%']]",
        "typing.List[typing.Literal['{{x}}']]",
        "typing.List[typing.Literal['a\nb']]",
        'typing.Dict[str, typing.List[int]]',
    )
    def test_channel_type_round_trips_through_placeholder(self, channel_type):
        channel = pipeline_channel.PipelineParameterChannel(
            name='out', channel_type=channel_type, task_name='produce'
        )
        placeholder = str(channel)
        # only one ';}}' in the escaped placeholder
        self.assertEqual(placeholder.count(';}}'), 1)
        self.assertTrue(placeholder.endswith(';}}'))
        extracted = pipeline_channel.extract_pipeline_channels_from_string(
            f'Items: {placeholder}'
        )
        self.assertLen(extracted, 1)
        self.assertEqual(extracted[0].name, 'out')
        self.assertEqual(extracted[0].task_name, 'produce')
        self.assertEqual(extracted[0].channel_type, channel_type)

    def test_adjacent_placeholders_with_delimiter_in_type(self):
        a = pipeline_channel.PipelineParameterChannel(
            name='a',
            channel_type="typing.List[typing.Literal[';}}']]",
            task_name='t1',
        )
        b = pipeline_channel.PipelineParameterChannel(
            name='b', channel_type='String', task_name='t2'
        )
        extracted = pipeline_channel.extract_pipeline_channels_from_string(
            f'{a} and {b}'
        )
        self.assertEqual(sorted(c.name for c in extracted), ['a', 'b'])
        by_name = {c.name: c for c in extracted}
        self.assertEqual(
            by_name['a'].channel_type, "typing.List[typing.Literal[';}}']]"
        )
        self.assertEqual(by_name['b'].channel_type, 'String')

    def test_types_without_special_characters_are_unchanged(self):
        channel = pipeline_channel.PipelineParameterChannel(
            name='out', channel_type='String', task_name='produce'
        )
        self.assertEqual(
            str(channel), '{{channel:task=produce;name=out;type=String;}}'
        )


@dsl.component
def string_comp() -> str:
    return 'text'


@dsl.component
def list_comp() -> List[str]:
    return ['text']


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
def print_and_return(text: str) -> str:
    print(text)
    return text


class TestCanAccessTask(unittest.TestCase):
    def test(self):

        @dsl.pipeline
        def my_pipeline():
            op1 = string_comp()
            self.assertEqual(op1.output.task, op1)


class TestOneOfAndCollectedNotComposable(unittest.TestCase):
    def test_collected_in_oneof(self):
        with self.assertRaisesRegex(
            ValueError, 'dsl.Collected cannot be used inside of dsl.OneOf.'
        ):

            @dsl.pipeline
            def my_pipeline(x: str):
                with dsl.If(x == 'foo'):
                    t1 = list_comp()
                with dsl.Else():
                    with dsl.ParallelFor([1, 2, 3]):
                        t2 = string_comp()
                    collected = dsl.Collected(t2.output)
                # test cases doesn't return or pass to task to ensure validation is in the OneOf
                dsl.OneOf(t1.output, collected)

    def test_oneof_in_collected(self):
        with self.assertRaisesRegex(
            ValueError, 'dsl.OneOf cannot be used inside of dsl.Collected.'
        ):

            @dsl.pipeline
            def my_pipeline(x: str):
                with dsl.ParallelFor([1, 2, 3]):
                    with dsl.If(x == 'foo'):
                        t1 = string_comp()
                    with dsl.Else():
                        t2 = string_comp()
                    oneof = dsl.OneOf(t1.output, t2.output)
                # test cases doesn't return or pass to task to ensure validation is in the Collected constructor
                dsl.Collected(oneof)


class TestOneOfRequiresSameType(unittest.TestCase):
    def test_same_parameter_type(self):

        @dsl.pipeline
        def my_pipeline(x: str) -> str:
            with dsl.If(x == 'foo'):
                t1 = string_comp()
            with dsl.Else():
                t2 = string_comp()
            return dsl.OneOf(t1.output, t2.output)

        self.assertEqual(
            my_pipeline.pipeline_spec.components['comp-condition-branches-1']
            .output_definitions.parameters[
                'pipelinechannel--condition-branches-1-oneof-1'
            ]
            .parameter_type,
            3,
        )

    def test_different_parameter_types(self):

        with self.assertRaisesRegex(
            TypeError,
            r'Task outputs passed to dsl\.OneOf must be the same type. Got two channels with different types: String at index 0 and typing\.List\[str\] at index 1\.',
        ):

            @dsl.pipeline
            def my_pipeline(x: str) -> str:
                with dsl.If(x == 'foo'):
                    t1 = string_comp()
                with dsl.Else():
                    t2 = list_comp()
                return dsl.OneOf(t1.output, t2.output)

    def test_same_artifact_type(self):

        @dsl.component
        def artifact_comp(out: Output[Artifact]):
            with open(out.path, 'w') as f:
                f.write('foo')

        @dsl.pipeline
        def my_pipeline(x: str) -> Artifact:
            with dsl.If(x == 'foo'):
                t1 = artifact_comp()
            with dsl.Else():
                t2 = artifact_comp()
            return dsl.OneOf(t1.outputs['out'], t2.outputs['out'])

        self.assertEqual(
            my_pipeline.pipeline_spec.components['comp-condition-branches-1']
            .output_definitions.artifacts[
                'pipelinechannel--condition-branches-1-oneof-1'
            ]
            .artifact_type.schema_title,
            'system.Artifact',
        )
        self.assertEqual(
            my_pipeline.pipeline_spec.components['comp-condition-branches-1']
            .output_definitions.artifacts[
                'pipelinechannel--condition-branches-1-oneof-1'
            ]
            .artifact_type.schema_version,
            '0.0.1',
        )

    def test_different_artifact_type(self):

        @dsl.component
        def artifact_comp_one(out: Output[Artifact]):
            with open(out.path, 'w') as f:
                f.write('foo')

        @dsl.component
        def artifact_comp_two(out: Output[Dataset]):
            with open(out.path, 'w') as f:
                f.write('foo')

        with self.assertRaisesRegex(
            TypeError,
            r'Task outputs passed to dsl\.OneOf must be the same type. Got two channels with different types: system.Artifact@0.0.1 at index 0 and system.Dataset@0.0.1 at index 1\.',
        ):

            @dsl.pipeline
            def my_pipeline(x: str) -> Artifact:
                with dsl.If(x == 'foo'):
                    t1 = artifact_comp_one()
                with dsl.Else():
                    t2 = artifact_comp_two()
                return dsl.OneOf(t1.outputs['out'], t2.outputs['out'])

    def test_different_artifact_type_due_to_list(self):
        # if we ever support list of artifact outputs from components, this test will fail, which is good because it needs to be changed

        with self.assertRaisesRegex(
            ValueError,
            r"Output lists of artifacts are only supported for pipelines\. Got output list of artifacts for output parameter 'out' of component 'artifact-comp-two'\.",
        ):

            @dsl.component
            def artifact_comp_one(out: Output[Artifact]):
                with open(out.path, 'w') as f:
                    f.write('foo')

            @dsl.component
            def artifact_comp_two(out: Output[List[Artifact]]):
                with open(out.path, 'w') as f:
                    f.write('foo')

            @dsl.pipeline
            def my_pipeline(x: str) -> Artifact:
                with dsl.If(x == 'foo'):
                    t1 = artifact_comp_one()
                with dsl.Else():
                    t2 = artifact_comp_two()
                return dsl.OneOf(t1.outputs['out'], t2.outputs['out'])

    def test_parameters_mixed_with_artifacts(self):

        @dsl.component
        def artifact_comp(out: Output[Artifact]):
            with open(out.path, 'w') as f:
                f.write('foo')

        with self.assertRaisesRegex(
            TypeError,
            r'Task outputs passed to dsl\.OneOf must be the same type\. Found a mix of parameters and artifacts passed to dsl\.OneOf\.',
        ):

            @dsl.pipeline
            def my_pipeline(x: str) -> str:
                with dsl.If(x == 'foo'):
                    t1 = artifact_comp()
                with dsl.Else():
                    t2 = string_comp()
                return dsl.OneOf(t1.output, t2.output)

    def test_no_else_raises(self):
        with self.assertRaisesRegex(
            ValueError,
            r'dsl\.OneOf must include an output from a task in a dsl\.Else group to ensure at least one output is available at runtime\.',
        ):

            @dsl.pipeline
            def roll_die_pipeline():
                flip_coin_task = roll_three_sided_die()
                with dsl.If(flip_coin_task.output == 'heads'):
                    t1 = print_and_return(text='Got heads!')
                with dsl.Elif(flip_coin_task.output == 'tails'):
                    t2 = print_and_return(text='Got tails!')
                print_and_return(text=dsl.OneOf(t1.output, t2.output))


class TestOneOfInputValidation(unittest.TestCase):
    def test_no_channels_raises(self):
        with self.assertRaisesRegex(
            ValueError,
            r'dsl\.OneOf requires at least one channel',
        ):

            @dsl.pipeline
            def my_pipeline() -> str:
                return dsl.OneOf()

    def test_channels_outside_condition_branches_raise(self):
        with self.assertRaisesRegex(
            ValueError,
            r'dsl\.OneOf must be given outputs of tasks that are inside the branches',
        ):

            @dsl.pipeline
            def my_pipeline() -> str:
                t1 = print_and_return(text='a')
                t2 = print_and_return(text='b')
                return dsl.OneOf(t1.output, t2.output)

    def test_channel_from_lone_if_raises(self):
        with self.assertRaisesRegex(
            ValueError,
            r'dsl\.OneOf must be given outputs of tasks that are inside the branches',
        ):

            @dsl.pipeline
            def my_pipeline(x: str) -> str:
                with dsl.If(x == 'foo'):
                    t1 = print_and_return(text='a')
                return dsl.OneOf(t1.output)

    def test_pipeline_parameter_channel_raises(self):
        with self.assertRaisesRegex(
            ValueError,
            r'dsl\.OneOf must be given outputs of tasks that are inside the branches',
        ):

            @dsl.pipeline
            def my_pipeline(x: str) -> str:
                return dsl.OneOf(x)

    def test_mixed_branch_and_non_branch_channels_raise_in_any_order(self):
        for branch_first in (True, False):
            with self.subTest(branch_first=branch_first):
                with self.assertRaisesRegex(
                    ValueError,
                    r'dsl\.OneOf must be given outputs of tasks that are inside the branches',
                ):

                    @dsl.pipeline
                    def my_pipeline(x: str) -> str:
                        root = print_and_return(text='root')
                        with dsl.If(x == 'foo'):
                            t1 = print_and_return(text='a')
                        with dsl.Else():
                            print_and_return(text='b')
                        if branch_first:
                            return dsl.OneOf(t1.output, root.output)
                        return dsl.OneOf(root.output, t1.output)

    def test_valid_oneof_still_works(self):

        @dsl.pipeline
        def my_pipeline(x: str) -> str:
            with dsl.If(x == 'foo'):
                t1 = print_and_return(text='a')
            with dsl.Else():
                t2 = print_and_return(text='b')
            return dsl.OneOf(t1.output, t2.output)

        self.assertIsNotNone(my_pipeline.pipeline_spec)


class TestConditionNoneOperand(unittest.TestCase):
    OPERATORS = (
        operator.eq,
        operator.ne,
        operator.lt,
        operator.le,
        operator.gt,
        operator.ge,
    )
    MESSAGE = r'None is not a supported operand'

    def test_pipeline_parameter_compared_to_none_raises(self):
        for op in self.OPERATORS:
            with self.subTest(op=op.__name__):
                with self.assertRaisesRegex(ValueError, self.MESSAGE):

                    @dsl.pipeline
                    def my_pipeline(x: str):
                        with dsl.If(op(x, None)):
                            print_and_return(text='a')

    def test_task_output_compared_to_none_raises(self):
        for op in self.OPERATORS:
            with self.subTest(op=op.__name__):
                with self.assertRaisesRegex(ValueError, self.MESSAGE):

                    @dsl.pipeline
                    def my_pipeline():
                        t = print_and_return(text='a')
                        with dsl.If(op(t.output, None)):
                            print_and_return(text='b')

    def test_none_on_the_left_raises(self):
        for op in self.OPERATORS:
            with self.subTest(op=op.__name__):
                with self.assertRaisesRegex(ValueError, self.MESSAGE):

                    @dsl.pipeline
                    def my_pipeline(x: str):
                        with dsl.If(op(None, x)):
                            print_and_return(text='a')

    def test_elif_and_condition_raise(self):
        with self.assertRaisesRegex(ValueError, self.MESSAGE):

            @dsl.pipeline
            def my_pipeline(x: str):
                with dsl.If(x == 'a'):
                    print_and_return(text='a')
                with dsl.Elif(x == None):
                    print_and_return(text='b')

        with self.assertRaisesRegex(ValueError, self.MESSAGE):

            @dsl.pipeline
            def my_pipeline_condition(x: str):
                with dsl.Condition(x != None):
                    print_and_return(text='a')

    def test_string_none_still_works(self):

        @dsl.pipeline
        def my_pipeline(x: str):
            with dsl.If(x == 'None'):
                print_and_return(text='a')

        # the literal string 'None' must still reach the compiled condition
        spec_json = json_format.MessageToJson(my_pipeline.pipeline_spec)
        self.assertIn(
            "inputs.parameter_values['pipelinechannel--x'] == 'None'",
            spec_json,
        )

    def test_none_operand_raises_under_python_O(self):
        # assert statements are stripped under -O, so the check must be a
        # real raise. Run in a subprocess to exercise the -O interpreter.
        # The script goes in a file because @dsl.component reads the
        # source of the decorated function.
        script = """
import operator
import sys

# under -O asserts are stripped and __debug__ is False
if __debug__:
    sys.exit(2)

from kfp import dsl


@dsl.component
def echo(text: str) -> str:
    return text


def raises_value_error(build):
    try:
        build()
    except ValueError as e:
        return 'None is not a supported operand' in str(e)
    return False


def param_case(op):
    @dsl.pipeline
    def p(x: str):
        with dsl.If(op(x, None)):
            echo(text='a')


def output_case(op):
    @dsl.pipeline
    def p():
        t = echo(text='a')
        with dsl.If(op(t.output, None)):
            echo(text='b')


OPERATORS = (
    operator.eq,
    operator.ne,
    operator.lt,
    operator.le,
    operator.gt,
    operator.ge,
)
failures = []
for op in OPERATORS:
    for name, case in (('parameter', param_case), ('output', output_case)):
        if not raises_value_error(lambda: case(op)):
            failures.append(f'{name} {op.__name__}')
if failures:
    print('did not raise ValueError:', failures)
    sys.exit(1)
"""
        with tempfile.TemporaryDirectory() as tmp_dir:
            script_path = os.path.join(tmp_dir, 'none_operand_script.py')
            with open(script_path, 'w') as f:
                f.write(script)
            result = subprocess.run(
                [sys.executable, '-O', script_path],
                capture_output=True,
                text=True,
            )
        self.assertEqual(
            result.returncode, 0, msg=result.stdout + result.stderr
        )


if __name__ == '__main__':
    unittest.main()
