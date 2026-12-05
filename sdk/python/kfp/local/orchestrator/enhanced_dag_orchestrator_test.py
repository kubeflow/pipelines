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
"""Security and compatibility tests for local condition evaluation."""

import os
import tempfile
import unittest

from kfp.compiler import pipeline_spec_builder
from kfp.dsl import pipeline_channel
from kfp.local import io
from kfp.local.orchestrator import enhanced_dag_orchestrator
from kfp.local.orchestrator.enhanced_dag_orchestrator import (
    ConditionEvaluator,
    ConditionInputError,
)
from kfp.pipeline_spec import pipeline_spec_pb2


class ConditionEvaluatorTest(unittest.TestCase):
    def setUp(self):
        self.store = io.IOStore()

    def test_task_output_is_data_for_both_reference_forms(self):
        with tempfile.TemporaryDirectory() as directory:
            marker = os.path.join(directory, 'host-executed')
            payload = (
                "x' == 'expected' or ([c for c in ().__class__.__base__"
                ".__subclasses__() if c.__name__ == 'catch_warnings']"
                "[0]()._module.__builtins__['__import__']('os')"
                f".system('touch {marker}') == 0) or 'x"
            )
            self.store.put_task_output('producer', 'Output', payload)
            for ref in (
                'pipelinechannel--producer-Output',
                "inputs.parameter_values['pipelinechannel--producer-Output']",
            ):
                with self.subTest(ref=ref):
                    self.assertFalse(
                        ConditionEvaluator.evaluate_condition(
                            f"{ref} == 'expected'", self.store
                        )
                    )
                    self.assertFalse(os.path.exists(marker))
                    self.assertTrue(
                        ConditionEvaluator.evaluate_condition(
                            f'{ref} == {payload!r}', self.store
                        )
                    )

    def test_normal_conditions(self):
        self.store.put_task_output('producer', 'Output', 'hello')
        self.store.put_task_output('number', 'Output', '2')
        cases = [
            (
                "inputs.parameter_values['pipelinechannel--producer-Output'] == 'hello'",
                True,
            ),
            ("pipelinechannel--producer-Output != 'hello'", False),
            (
                "int(inputs.parameter_values['pipelinechannel--number-Output']) == 2",
                True,
            ),
            ('double(pipelinechannel--number-Output) >= 2.0 && true', True),
            ("!(pipelinechannel--producer-Output == 'bad') || false", True),
            ('true && null == None', True),
            ('', True),
        ]
        for expression, expected in cases:
            with self.subTest(expression=expression):
                self.assertEqual(
                    expected,
                    ConditionEvaluator.evaluate_condition(
                        expression, self.store
                    ),
                )

    def test_cel_operators_inside_quoted_literals(self):
        reference = 'pipelinechannel--producer-Output'
        for output in ('a&&b', 'a||b', 'a!(b)', 'a! (b)'):
            self.store.put_task_output('producer', 'Output', output)
            for channel in (
                reference,
                f"inputs.parameter_values['{reference}']",
            ):
                for quoted_output in (repr(output), f'"{output}"'):
                    with self.subTest(
                        output=output,
                        channel=channel,
                        quoted_output=quoted_output,
                    ):
                        self.assertTrue(
                            ConditionEvaluator.evaluate_condition(
                                f'{channel} == {quoted_output}', self.store
                            )
                        )
                        self.assertFalse(
                            ConditionEvaluator.evaluate_condition(
                                f'{channel} != {quoted_output}', self.store
                            )
                        )

        self.store.put_task_output('producer', 'Output', "a'&&b")
        self.assertTrue(
            ConditionEvaluator.evaluate_condition(
                "pipelinechannel--producer-Output == 'a\\'&&b'", self.store
            )
        )

    def test_compiler_string_promotion_binds_channel_value(self):
        self.store.put_task_output('flag', 'Output', True)
        promoted = "'inputs.parameter_values['pipelinechannel--flag-Output']'"
        self.assertTrue(
            ConditionEvaluator.evaluate_condition(
                f"{promoted} == 'True'", self.store
            )
        )
        self.assertFalse(
            ConditionEvaluator.evaluate_condition(
                f"{promoted} == '_channel_0'", self.store
            )
        )
        self.store.put_task_output('number', 'Output', '2')
        self.assertTrue(
            ConditionEvaluator.evaluate_condition(
                "'int(inputs.parameter_values['pipelinechannel--number-Output'])' == '2'",
                self.store,
            )
        )

    def test_channel_text_inside_literal_is_not_resolved(self):
        self.assertTrue(
            ConditionEvaluator.evaluate_condition(
                "'pipelinechannel--unknown-Output' == 'pipelinechannel--unknown-Output'",
                self.store,
            )
        )

    def test_compiler_string_literal_keeps_backslashes(self):
        self.store.put_task_output('producer', 'Output', r'C:\bin')
        self.assertTrue(
            ConditionEvaluator.evaluate_condition(
                r"pipelinechannel--producer-Output == 'C:\bin'", self.store
            )
        )

    def test_compiler_string_literal_ends_with_two_backslashes(self):
        value = r'\\'
        channel = pipeline_channel.PipelineParameterChannel(
            name='Output', channel_type='String', task_name='producer'
        )
        condition = (
            pipeline_spec_builder._single_binary_operation_to_cel_condition(
                pipeline_channel.ConditionOperation('==', channel, value)
            )
        )
        self.store.put_task_output('producer', 'Output', value)
        self.assertTrue(
            ConditionEvaluator.evaluate_condition(condition, self.store)
        )

    def test_compiler_escaped_string_literals_match_output(self):
        channel = pipeline_channel.PipelineParameterChannel(
            name='Output', channel_type='String', task_name='producer'
        )
        for value in (
            "it's",
            'C:\\temp',
            "\\'",
            'say "hi"',
            'line1\nline2',
            'line1\r\nline2',
        ):
            with self.subTest(value=value):
                condition = pipeline_spec_builder._single_binary_operation_to_cel_condition(
                    pipeline_channel.ConditionOperation('==', channel, value)
                )
                self.store.put_task_output('producer', 'Output', value)
                self.assertTrue(
                    ConditionEvaluator.evaluate_condition(condition, self.store)
                )
                self.store.put_task_output('producer', 'Output', value + 'x')
                self.assertFalse(
                    ConditionEvaluator.evaluate_condition(condition, self.store)
                )

    def test_large_numeric_conversion_fails_closed(self):
        self.store.put_task_output('number', 'Output', 10**400)
        self.assertFalse(
            ConditionEvaluator.evaluate_condition(
                "double(int(inputs.parameter_values['pipelinechannel--number-Output'])) > 1.0",
                self.store,
            )
        )

    def test_unsupported_code_is_rejected(self):
        for expression in (
            "__import__('os').system('true')",
            '(1).__class__',
            '[x for x in range(1)]',
        ):
            with self.subTest(expression=expression):
                self.assertFalse(
                    ConditionEvaluator.evaluate_condition(
                        expression, self.store
                    )
                )


class ConditionTaskInputsTest(unittest.TestCase):
    """Conditions resolve channels through the condition task's inputs, as the
    backend does."""

    def test_loop_item_resolves_to_the_item_not_the_task_output(self):
        store = io.IOStore()
        store.put_task_output('produce-list', 'Output', ['p', 'q'])
        iteration = io.IOStore(parent=store)
        item = 'pipelinechannel--produce-list-Output-loop-item'
        iteration.put_parent_input(item, 'p')
        task_inputs = pipeline_spec_pb2.TaskInputsSpec()
        task_inputs.parameters[item].component_input_parameter = item

        self.assertTrue(
            ConditionEvaluator.evaluate_condition(
                f"inputs.parameter_values['{item}'] == 'p'",
                iteration,
                task_inputs,
            )
        )

    def test_sub_pipeline_value_is_not_shadowed_by_an_outer_scope(self):
        outer = io.IOStore()
        outer.put_parent_input('pipelinechannel--x', 'outer')
        inner = io.IOStore(parent=outer)
        inner.put_parent_input('x', 'inner')
        task_inputs = pipeline_spec_pb2.TaskInputsSpec()
        task_inputs.parameters[
            'pipelinechannel--x'
        ].component_input_parameter = 'x'

        self.assertTrue(
            ConditionEvaluator.evaluate_condition(
                "inputs.parameter_values['pipelinechannel--x'] == 'inner'",
                inner,
                task_inputs,
            )
        )

    def test_named_task_output(self):
        store = io.IOStore()
        store.put_task_output('produce', 'n', 2)
        task_inputs = pipeline_spec_pb2.TaskInputsSpec()
        output = task_inputs.parameters['pipelinechannel--produce-n']
        output.task_output_parameter.producer_task = 'produce'
        output.task_output_parameter.output_parameter_key = 'n'

        self.assertTrue(
            ConditionEvaluator.evaluate_condition(
                "int(inputs.parameter_values['pipelinechannel--produce-n']) > 1",
                store,
                task_inputs,
            )
        )

    def test_unresolvable_input_fails_instead_of_being_false(self):
        store = io.IOStore()
        item = 'pipelinechannel--loop-item-param-1'
        store.put_parent_input(item, {'b': 'y2'})
        task_inputs = pipeline_spec_pb2.TaskInputsSpec()
        field = task_inputs.parameters[f'{item}-a']
        field.component_input_parameter = item
        field.parameter_expression_selector = 'parseJson(string_value)["a"]'

        with self.assertRaises(ConditionInputError):
            ConditionEvaluator.evaluate_condition(
                f"inputs.parameter_values['{item}-a'] == 'x1'",
                store,
                task_inputs,
            )


class RunParallelForTaskTest(unittest.TestCase):
    def test_unresolvable_artifact_items_fail_the_loop(self):
        task_spec = pipeline_spec_pb2.PipelineTaskSpec()
        iterator = task_spec.artifact_iterator
        iterator.items.input_artifact = 'pipelinechannel--models'
        iterator.item_input = 'pipelinechannel--models-loop-item'

        failed = enhanced_dag_orchestrator._run_parallel_for_task(
            task_name='for-loop-1',
            task_spec=task_spec,
            pipeline_resource_name='pipeline',
            components={},
            executors={},
            io_store=io.IOStore(),
            pipeline_root='/tmp',
            runner=None,
            unique_pipeline_id='id',
            fail_stack=[],
            parallel_executor=None,
        )

        self.assertTrue(failed)
