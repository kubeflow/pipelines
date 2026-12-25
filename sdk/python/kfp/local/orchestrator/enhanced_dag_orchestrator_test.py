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
from typing import Any, Dict, Tuple
from unittest import mock

from kfp.compiler import pipeline_spec_builder
from kfp.dsl import pipeline_channel
from kfp.local import io, status
from kfp.local.orchestrator import enhanced_dag_orchestrator, orchestrator_utils
from kfp.local.orchestrator.enhanced_dag_orchestrator import (
    ConditionError,
    ConditionEvaluator,
    ConditionInputError,
)
from kfp.local.orchestrator.orchestrator_utils import OrchestratorUtils
from kfp.pipeline_spec import pipeline_spec_pb2

_ALL_UPSTREAM_TASKS_COMPLETED = pipeline_spec_pb2.PipelineTaskSpec.TriggerPolicy.TriggerStrategy.ALL_UPSTREAM_TASKS_COMPLETED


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

    def test_quoted_non_string_channel_fails_like_the_backend(self):
        # The compiler quotes an int, double or bool channel that it compares
        # with a string (#15342). CEL can't parse that, so the backend fails
        # the condition, whatever else it contains, such as an Else branch's
        # negation.
        self.store.put_task_output('flag', 'Output', True)
        self.store.put_task_output('number', 'Output', 2)
        flag = "'inputs.parameter_values['pipelinechannel--flag-Output']'"
        number = (
            "'int(inputs.parameter_values['pipelinechannel--number-Output'])'"
        )
        for condition in [
            f"{flag} == 'True'",
            f"{number} == '2'",
            f"{number} != '5'",
            f"!({number} == '2')",
            f"false && {number} == '2'",
        ]:
            with self.subTest(condition=condition):
                with self.assertRaises(ConditionError):
                    ConditionEvaluator.evaluate_condition(condition, self.store)
        # In double quotes, the same text is a CEL string literal.
        self.assertTrue(
            ConditionEvaluator.evaluate_condition(
                '"inputs.parameter_values[\'pipelinechannel--flag-Output\']" '
                "== 'inputs.parameter_values[\\'pipelinechannel--flag-Output\\']'",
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

    def test_evaluation_errors_fail_instead_of_being_false(self):
        # The backend fails the condition task on a CEL evaluation error.
        self.store.put_task_output('number', 'Output', 10**400)
        with self.assertRaises(ConditionError):
            ConditionEvaluator.evaluate_condition(
                "double(int(inputs.parameter_values['pipelinechannel--number-Output'])) > 1.0",
                self.store,
            )
        # An Else branch negates the condition of the If branch.
        self.store.put_parent_input('x', 9223372036854775807)
        task_inputs = pipeline_spec_pb2.TaskInputsSpec()
        task_inputs.parameters['x'].component_input_parameter = 'x'
        with self.assertRaises(ConditionError):
            ConditionEvaluator.evaluate_condition(
                "!(int(inputs.parameter_values['x']) > 0)",
                self.store,
                task_inputs,
            )

    def test_unsupported_code_is_rejected(self):
        for expression in (
            "__import__('os').system('true')",
            '(1).__class__',
            '[x for x in range(1)]',
        ):
            with self.subTest(expression=expression):
                with self.assertRaises(ConditionError):
                    ConditionEvaluator.evaluate_condition(
                        expression, self.store
                    )

    def test_int_literals_must_fit_an_int64(self):
        # The backend's CEL parser rejects other int literals, which the
        # compiler emits for larger Python ints.
        self.store.put_task_output('number', 'Output', 1)
        number = (
            "int(inputs.parameter_values['pipelinechannel--number-Output'])"
        )
        for comparison in [
            '< 9223372036854775807',
            '> -9223372036854775808',
        ]:
            with self.subTest(comparison=comparison):
                self.assertTrue(
                    ConditionEvaluator.evaluate_condition(
                        f'{number} {comparison}', self.store
                    )
                )
        for comparison in [
            '< 9223372036854775808',
            '> -9223372036854775809',
        ]:
            with self.subTest(comparison=comparison):
                with self.assertRaises(ConditionError):
                    ConditionEvaluator.evaluate_condition(
                        f'{number} {comparison}', self.store
                    )


class CelSemanticsTest(unittest.TestCase):
    """Conditions convert and compare values as cel-go, which the backend uses,
    does."""

    def evaluate(self, condition: str, x: Any, y: Any = None) -> bool:
        """Evaluates a condition over channels x and y with the given
        values."""
        store = io.IOStore()
        task_inputs = pipeline_spec_pb2.TaskInputsSpec()
        for name, value in [('x', x), ('y', y)]:
            store.put_parent_input(name, value)
            task_inputs.parameters[name].component_input_parameter = name
        return ConditionEvaluator.evaluate_condition(
            condition, store, task_inputs
        )

    def test_int_conversion(self):
        condition = "int(inputs.parameter_values['x']) > 0"
        for x, expected in [
            # The largest float64 below 2**63.
            (9223372036854774784, True),
            (-9223372036854774784, False),
            (1.9, True),
            (-1.9, False),
            (0.5, False),
            ('123', True),
            ('-456', False),
            ('+7', True),
            ('00012', True),
            ('9223372036854775807', True),
        ]:
            with self.subTest(x=x):
                self.assertEqual(self.evaluate(condition, x), expected)
        for x in [
            # Rounds to 2**63 as a float64.
            9223372036854775807,
            # cel-go also rejects -2**63 itself.
            -9223372036854775808,
            1e19,
            float('inf'),
            float('nan'),
            'abc',
            '',
            ' 1',
            '1_000',
            '0x10',
            '1.5',
            '9223372036854775808',
            '\u0661',
            True,
            [1],
        ]:
            with self.subTest(x=x):
                with self.assertRaises(ConditionError):
                    self.evaluate(condition, x)

    def test_double_conversion(self):
        condition = "double(inputs.parameter_values['x']) > 0.0"
        for x, expected in [
            (2, True),
            ('2', True),
            ('.5', True),
            ('1e5', True),
            ('1_000.5', True),
            ('0x1p-2', True),
            ('0x_1p-2', True),
            ('Infinity', True),
            ('-inf', False),
            ('1e-400', False),
        ]:
            with self.subTest(x=x):
                self.assertEqual(self.evaluate(condition, x), expected)
        for x in ['1e400', '+nan', ' 2', '0x10', 'abc', '', '\u0661', True]:
            with self.subTest(x=x):
                with self.assertRaises(ConditionError):
                    self.evaluate(condition, x)

    def test_comparing_incompatible_types_fails(self):
        for condition, x in [
            ("inputs.parameter_values['x'] < 'a'", 1),
            ("inputs.parameter_values['x'] < 5.0", '3'),
        ]:
            with self.subTest(condition=condition):
                with self.assertRaises(ConditionError):
                    self.evaluate(condition, x)

    def test_bools_are_not_numbers(self):
        # CEL's heterogeneous equality finds a bool and a number unequal, and
        # CEL can't order them.
        x = "inputs.parameter_values['x']"
        for condition, value, expected in [
            (f'{x} == 1', True, False),
            (f'{x} != 1', True, True),
            (f'1.0 == {x}', True, False),
            (f'{x} == false', 0, False),
            (f'{x} < true', False, True),
        ]:
            with self.subTest(condition=condition, value=value):
                self.assertEqual(self.evaluate(condition, value), expected)
        for condition, value in [
            (f'{x} < 2', True),
            (f'0 <= {x}', True),
            (f'{x} > false', 1),
            (f'true >= {x}', 1.0),
        ]:
            with self.subTest(condition=condition, value=value):
                with self.assertRaises(ConditionError):
                    self.evaluate(condition, value)

    def test_lists_and_maps_compare_their_elements_like_cel(self):
        equal = "inputs.parameter_values['x'] == inputs.parameter_values['y']"
        for x, y, expected in [
            ([1], [1.0], True),
            ([True], [1], False),
            ([[True]], [[1]], False),
            ({'a': True}, {'a': 1}, False),
            ({'a': [1]}, {'a': [1.0]}, True),
        ]:
            with self.subTest(x=x, y=y):
                self.assertEqual(self.evaluate(equal, x, y), expected)
        with self.assertRaises(ConditionError):
            self.evaluate(
                "inputs.parameter_values['x'] < inputs.parameter_values['y']",
                [1],
                [2],
            )

    def test_logical_operators_ignore_errors_that_do_not_decide_them(self):
        # Like CEL's commutative && and ||, which Elif and Else branches use.
        overflow = "int(inputs.parameter_values['x']) > 0"
        y_is_a = "inputs.parameter_values['y'] == 'a'"
        for condition, y, expected in [
            (f'!({overflow}) && {y_is_a}', 'b', False),
            (f'{y_is_a} && !({overflow})', 'b', False),
            (f'{overflow} || {y_is_a}', 'a', True),
            (f'{y_is_a} || {overflow}', 'a', True),
        ]:
            with self.subTest(condition=condition, y=y):
                self.assertEqual(
                    self.evaluate(condition, 9223372036854775807, y), expected
                )
        for condition, y in [
            (f'!({overflow}) && {y_is_a}', 'a'),
            (f'{overflow} || {y_is_a}', 'b'),
        ]:
            with self.subTest(condition=condition, y=y):
                with self.assertRaises(ConditionError):
                    self.evaluate(condition, 9223372036854775807, y)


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
        inner.put_parent_input('bound_x', 'inner')
        # A resolver that ignores the binding finds this value or the outer one.
        inner.put_parent_input('x', 'competing')
        task_inputs = pipeline_spec_pb2.TaskInputsSpec()
        task_inputs.parameters[
            'pipelinechannel--x'
        ].component_input_parameter = 'bound_x'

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

    def test_channel_values_have_float64_numbers(self):
        store = io.IOStore()
        store.put_parent_input('x', 9007199254740993)
        store.put_parent_input('config', '{"id": 9007199254740993}')
        store.put_task_output('producer', 'Output', -9007199254740993)
        task_inputs = pipeline_spec_pb2.TaskInputsSpec()
        task_inputs.parameters[
            'pipelinechannel--x'
        ].component_input_parameter = 'x'
        selected = task_inputs.parameters['pipelinechannel--config-id']
        selected.component_input_parameter = 'config'
        selected.parameter_expression_selector = 'parseJson(string_value)["id"]'
        for condition, expected in [
            (
                "int(inputs.parameter_values['pipelinechannel--x']) == "
                '9007199254740993',
                False,
            ),
            (
                "int(inputs.parameter_values['pipelinechannel--x']) == "
                '9007199254740992',
                True,
            ),
            (
                "inputs.parameter_values['pipelinechannel--config-id'] == "
                '9007199254740992.0',
                True,
            ),
            ('pipelinechannel--producer-Output == -9007199254740992.0', True),
        ]:
            with self.subTest(condition=condition):
                self.assertEqual(
                    ConditionEvaluator.evaluate_condition(
                        condition, store, task_inputs
                    ),
                    expected,
                )

    def test_channel_values_are_converted_for_condition_inputs(self):
        store = io.IOStore()
        store.put_parent_input('config', '{"id": 9007199254740993, "n": 5}')
        task_inputs = pipeline_spec_pb2.TaskInputsSpec()
        definitions = pipeline_spec_pb2.ComponentInputsSpec()
        for field in ['id', 'n']:
            channel = f'pipelinechannel--config-{field}'
            task_inputs.parameters[channel].component_input_parameter = 'config'
            task_inputs.parameters[
                channel
            ].parameter_expression_selector = (
                f'parseJson(string_value)["{field}"]'
            )
            definitions.parameters[
                channel
            ].parameter_type = pipeline_spec_pb2.ParameterType.STRING
        for condition in [
            "inputs.parameter_values['pipelinechannel--config-id'] == "
            "'9007199254740992'",
            "inputs.parameter_values['pipelinechannel--config-n'] == '5'",
        ]:
            with self.subTest(condition=condition):
                self.assertTrue(
                    ConditionEvaluator.evaluate_condition(
                        condition, store, task_inputs, definitions
                    )
                )
        definitions.parameters[
            'pipelinechannel--config-n'
        ].parameter_type = pipeline_spec_pb2.ParameterType.BOOLEAN
        with self.assertRaisesRegex(ConditionInputError, 'type mismatch'):
            ConditionEvaluator.evaluate_condition(
                "inputs.parameter_values['pipelinechannel--config-n'] == true",
                store,
                task_inputs,
                definitions,
            )


def _selected_input(
    parent: str,
    selector: str,
) -> pipeline_spec_pb2.TaskInputsSpec.InputParameterSpec:
    spec = pipeline_spec_pb2.TaskInputsSpec.InputParameterSpec()
    spec.component_input_parameter = parent
    spec.parameter_expression_selector = selector
    return spec


class FinalStatusTest(unittest.TestCase):
    """A cleanup task reads the final status the backend gives a condition or
    loop task."""

    def run_dag(
        self,
        producer: pipeline_spec_pb2.PipelineTaskSpec,
        producer_component: pipeline_spec_pb2.ComponentSpec,
        config: str,
        failing_tasks: Tuple[str, ...] = (),
    ) -> Tuple[status.Status, Dict[str, Dict[str, Any]]]:
        """Runs a DAG of the producer and a cleanup task reading its final
        status. A loop producer also has a task consuming its output.

        Returns:
            The DAG status and the arguments each executed task resolved.
        """
        dag = pipeline_spec_pb2.ComponentSpec()
        dag.dag.tasks['producer'].CopyFrom(producer)
        cleanup = dag.dag.tasks['cleanup']
        cleanup.component_ref.name = 'comp-task'
        cleanup.dependent_tasks.append('producer')
        cleanup.trigger_policy.strategy = _ALL_UPSTREAM_TASKS_COMPLETED
        cleanup.inputs.parameters[
            'status'
        ].task_final_status.producer_task = 'producer'
        if producer.HasField('parameter_iterator'):
            consumer = dag.dag.tasks['consumer']
            consumer.component_ref.name = 'comp-task'
            consumer.dependent_tasks.append('producer')
            output = consumer.inputs.parameters['values'].task_output_parameter
            output.producer_task = 'producer'
            output.output_parameter_key = 'pipelinechannel--echo-Output'
        resolved_arguments = {}

        def execute_task(
            task_name: str,
            task_spec: pipeline_spec_pb2.PipelineTaskSpec,
            io_store: io.IOStore,
            **kwargs: Any,
        ) -> Tuple[Dict[str, Any], status.Status]:
            if task_name in failing_tasks:
                return {}, status.Status.FAILURE
            resolved_arguments[task_name] = (
                OrchestratorUtils.make_task_arguments(
                    task_spec.inputs, io_store
                )
            )
            return {}, status.Status.SUCCESS

        with mock.patch.object(
            enhanced_dag_orchestrator, 'execute_task', side_effect=execute_task
        ):
            _, dag_status = enhanced_dag_orchestrator.run_enhanced_dag(
                pipeline_resource_name='pipeline',
                dag_component_spec=dag,
                executors={},
                components={
                    'comp-producer': producer_component,
                    'comp-task': pipeline_spec_pb2.ComponentSpec(),
                },
                dag_arguments={'config': config},
                pipeline_root='',
                runner=None,
                unique_pipeline_id='id',
                fail_stack=[],
            )
        return dag_status, resolved_arguments

    def condition(self) -> pipeline_spec_pb2.PipelineTaskSpec:
        condition = pipeline_spec_pb2.PipelineTaskSpec()
        condition.component_ref.name = 'comp-producer'
        condition.trigger_policy.condition = (
            "inputs.parameter_values['pipelinechannel--config-a'] == 'x'"
        )
        condition.inputs.parameters['pipelinechannel--config-a'].CopyFrom(
            _selected_input('config', 'parseJson(string_value)["a"]')
        )
        return condition

    def loop(self) -> pipeline_spec_pb2.PipelineTaskSpec:
        loop = pipeline_spec_pb2.PipelineTaskSpec()
        loop.component_ref.name = 'comp-producer'
        iterator = loop.parameter_iterator
        iterator.items.input_parameter = 'pipelinechannel--config-items'
        iterator.item_input = 'pipelinechannel--config-items-loop-item'
        loop.inputs.parameters['pipelinechannel--config-items'].CopyFrom(
            _selected_input('config', 'parseJson(string_value)["items"]')
        )
        return loop

    def loop_component(self) -> pipeline_spec_pb2.ComponentSpec:
        component = pipeline_spec_pb2.ComponentSpec()
        component.output_definitions.parameters[
            'pipelinechannel--echo-Output'
        ].parameter_type = pipeline_spec_pb2.ParameterType.LIST
        return component

    def assert_final_status(
        self,
        resolved_arguments: Dict[str, Dict[str, Any]],
        state: str,
    ) -> None:
        final_status = resolved_arguments['cleanup']['status']
        self.assertEqual(final_status['state'], state)
        self.assertEqual(
            final_status['error'].get('code'),
            2 if state == 'FAILED' else None,
        )

    def test_condition_with_missing_input_field_failed(self):
        dag_status, resolved_arguments = self.run_dag(
            self.condition(), pipeline_spec_pb2.ComponentSpec(), '{"b": 1}'
        )

        self.assertEqual(dag_status, status.Status.FAILURE)
        self.assert_final_status(resolved_arguments, 'FAILED')

    def test_false_condition_skipped(self):
        dag_status, resolved_arguments = self.run_dag(
            self.condition(), pipeline_spec_pb2.ComponentSpec(), '{"a": "y"}'
        )

        self.assertEqual(dag_status, status.Status.SUCCESS)
        self.assert_final_status(resolved_arguments, 'SKIPPED')

    def test_loop_with_missing_items_field_failed(self):
        dag_status, resolved_arguments = self.run_dag(
            self.loop(), self.loop_component(), '{"b": 1}'
        )

        self.assertEqual(dag_status, status.Status.FAILURE)
        self.assert_final_status(resolved_arguments, 'FAILED')

    def test_loop_with_failed_iteration_failed(self):
        dag_status, resolved_arguments = self.run_dag(
            self.loop(),
            self.loop_component(),
            '{"items": ["a", "b"]}',
            failing_tasks=('producer-iteration-1',),
        )

        self.assertEqual(dag_status, status.Status.FAILURE)
        self.assert_final_status(resolved_arguments, 'FAILED')

    def test_loop_without_iterations_skipped_with_empty_outputs(self):
        dag_status, resolved_arguments = self.run_dag(
            self.loop(), self.loop_component(), '{"items": []}'
        )

        self.assertEqual(dag_status, status.Status.SUCCESS)
        self.assert_final_status(resolved_arguments, 'SKIPPED')
        self.assertEqual(resolved_arguments['consumer'], {'values': []})


class RunParallelForTaskTest(unittest.TestCase):
    def test_unresolvable_or_unset_artifact_items_fail_the_loop(self):
        task_spec = pipeline_spec_pb2.PipelineTaskSpec()
        iterator = task_spec.artifact_iterator
        iterator.items.input_artifact = 'pipelinechannel--models'
        iterator.item_input = 'pipelinechannel--models-loop-item'
        unset_items = pipeline_spec_pb2.PipelineTaskSpec()
        unset_items.CopyFrom(task_spec)
        unset_items.inputs.artifacts[
            'pipelinechannel--models'
        ].component_input_artifact = 'models'
        unset_store = io.IOStore()
        unset_store.put_parent_input('models', None)

        for label, spec, store in [
            ('unresolvable', task_spec, io.IOStore()),
            ('unset', unset_items, unset_store),
        ]:
            with self.subTest(label):
                failed = enhanced_dag_orchestrator._run_parallel_for_task(
                    task_name='for-loop-1',
                    task_spec=spec,
                    pipeline_resource_name='pipeline',
                    components={},
                    executors={},
                    io_store=store,
                    pipeline_root='/tmp',
                    runner=None,
                    unique_pipeline_id='id',
                    fail_stack=[],
                    parallel_executor=None,
                )

                self.assertTrue(failed)
                self.assertEqual(store.get_task_status('for-loop-1'), 'FAILED')


class FailedTaskOutputsTest(unittest.TestCase):
    """A failed DAG or loop keeps the outputs its children produced, as the
    backend propagates each child's outputs when the child succeeds."""

    def run_dag(
        self,
        dag: pipeline_spec_pb2.ComponentSpec,
        components: Dict[str, pipeline_spec_pb2.ComponentSpec],
        results: Dict[str, Tuple[Dict[str, Any], status.Status]],
    ) -> Tuple[Dict[str, Any], status.Status, Dict[str, Dict[str, Any]]]:
        """Runs a DAG whose tasks return the given results.

        Returns:
            The DAG outputs and status, and the arguments that each task
            without a given result resolved.
        """
        resolved_arguments = {}

        def execute_task(
            task_name: str,
            task_spec: pipeline_spec_pb2.PipelineTaskSpec,
            io_store: io.IOStore,
            components: Dict[str, pipeline_spec_pb2.ComponentSpec],
            **kwargs: Any,
        ) -> Tuple[Dict[str, Any], status.Status]:
            if task_name in results:
                return results[task_name]
            resolved_arguments[task_name] = (
                OrchestratorUtils.make_task_arguments(
                    task_spec.inputs,
                    io_store,
                    components[task_spec.component_ref.name].input_definitions,
                    tolerate_missing_outputs=(
                        orchestrator_utils.tolerates_missing_upstream_outputs(
                            task_spec
                        )
                    ),
                )
            )
            return {}, status.Status.SUCCESS

        with mock.patch.object(
            enhanced_dag_orchestrator, 'execute_task', side_effect=execute_task
        ):
            outputs, dag_status = enhanced_dag_orchestrator.run_enhanced_dag(
                pipeline_resource_name='pipeline',
                dag_component_spec=dag,
                executors={},
                components=components,
                dag_arguments={},
                pipeline_root='',
                runner=None,
                unique_pipeline_id='id',
                fail_stack=[],
            )
        return outputs, dag_status, resolved_arguments

    def test_failed_dag_keeps_outputs_of_children_that_produced_them(self):
        dag = pipeline_spec_pb2.ComponentSpec()
        dag.dag.tasks['produce'].component_ref.name = 'comp-task'
        fail = dag.dag.tasks['fail']
        fail.component_ref.name = 'comp-task'
        fail.dependent_tasks.append('produce')
        for output_key, producer_task in [
            ('produced', 'produce'),
            ('lost', 'fail'),
        ]:
            selector = dag.dag.outputs.parameters[
                output_key
            ].value_from_parameter
            selector.producer_subtask = producer_task
            selector.output_parameter_key = 'Output'

        outputs, dag_status, _ = self.run_dag(
            dag,
            {'comp-task': pipeline_spec_pb2.ComponentSpec()},
            {
                'produce': ({'Output': 'real'}, status.Status.SUCCESS),
                'fail': ({}, status.Status.FAILURE),
            },
        )

        self.assertEqual(dag_status, status.Status.FAILURE)
        self.assertEqual(outputs, {'produced': 'real'})

    def test_failed_loop_collects_outputs_of_iterations_in_order(self):
        output_key = 'pipelinechannel--scale-Output'
        dag = pipeline_spec_pb2.ComponentSpec()
        loop = dag.dag.tasks['loop']
        loop.component_ref.name = 'comp-loop'
        loop.parameter_iterator.items.raw = '[1, 2, 3]'
        loop.parameter_iterator.item_input = 'pipelinechannel--loop-item'
        consumer = dag.dag.tasks['consumer']
        consumer.component_ref.name = 'comp-consumer'
        consumer.dependent_tasks.append('loop')
        consumer.trigger_policy.strategy = _ALL_UPSTREAM_TASKS_COMPLETED
        output = consumer.inputs.parameters['values'].task_output_parameter
        output.producer_task = 'loop'
        output.output_parameter_key = output_key
        loop_component = pipeline_spec_pb2.ComponentSpec()
        loop_component.output_definitions.parameters[
            output_key
        ].parameter_type = pipeline_spec_pb2.ParameterType.LIST
        consumer_component = pipeline_spec_pb2.ComponentSpec()
        values = consumer_component.input_definitions.parameters['values']
        values.parameter_type = pipeline_spec_pb2.ParameterType.LIST
        values.default_value.list_value.values.add(number_value=-1)
        values.is_optional = True
        components = {
            'comp-loop': loop_component,
            'comp-consumer': consumer_component,
        }

        def succeeded(value: int) -> Tuple[Dict[str, Any], status.Status]:
            return {output_key: value}, status.Status.SUCCESS

        for label, failed_iteration, expected in [
            # A failed iteration that produced nothing is left out.
            ('nothing', ({}, status.Status.FAILURE), [10, 30]),
            # One that produced the output before failing contributes it.
            (
                'partial',
                ({output_key: 20}, status.Status.FAILURE),
                [10, 20, 30],
            ),
        ]:
            with self.subTest(label):
                _, dag_status, resolved_arguments = self.run_dag(
                    dag,
                    components,
                    {
                        'loop-iteration-0': succeeded(10),
                        'loop-iteration-1': failed_iteration,
                        'loop-iteration-2': succeeded(30),
                    },
                )
                self.assertEqual(dag_status, status.Status.FAILURE)
                self.assertEqual(
                    resolved_arguments['consumer'], {'values': expected}
                )

        # The collected output is missing only when no iteration produced it.
        _, _, resolved_arguments = self.run_dag(
            dag,
            components,
            {
                f'loop-iteration-{index}': ({}, status.Status.FAILURE)
                for index in range(3)
            },
        )
        self.assertEqual(resolved_arguments['consumer'], {'values': [-1]})
