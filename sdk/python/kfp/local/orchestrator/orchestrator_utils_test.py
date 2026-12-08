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
"""Tests for orchestrator_utils.py."""

import decimal
import unittest
from typing import List

from kfp.local import io
from kfp.local.orchestrator import orchestrator_utils
from kfp.local.orchestrator.orchestrator_utils import OrchestratorUtils
from kfp.pipeline_spec import pipeline_spec_pb2

_ParameterType = pipeline_spec_pb2.ParameterType


def _static_list_spec(
    selector: str,
    parent: str = 'config',
) -> pipeline_spec_pb2.TaskInputsSpec.InputParameterSpec:
    spec = pipeline_spec_pb2.TaskInputsSpec.InputParameterSpec()
    item = spec.parameter_list.items.add()
    item.component_input_parameter = parent
    item.parameter_expression_selector = selector
    return spec


def _selected_input(
    parent: str,
    selector: str,
) -> pipeline_spec_pb2.TaskInputsSpec.InputParameterSpec:
    spec = pipeline_spec_pb2.TaskInputsSpec.InputParameterSpec()
    spec.component_input_parameter = parent
    spec.parameter_expression_selector = selector
    return spec


class ResolveParameterInputTest(unittest.TestCase):
    def setUp(self):
        self.store = io.IOStore()
        self.store.put_parent_input(
            'config', {'name': 'first', 'nested': {'size': 2}}
        )

    def test_static_list_applies_struct_value_selectors(self):
        for selector, expected in {
            'struct_value.name': 'first',
            'struct_value.nested.size': 2,
        }.items():
            with self.subTest(selector):
                values = OrchestratorUtils._resolve_parameter_input(
                    'values', _static_list_spec(selector), self.store
                )
                self.assertEqual(values, [expected])

    def test_static_list_rejects_struct_value_selecting_a_struct(self):
        with self.assertRaisesRegex(ValueError, 'must resolve to a scalar'):
            OrchestratorUtils._resolve_parameter_input(
                'values', _static_list_spec('struct_value.nested'), self.store
            )

    def test_static_list_propagates_struct_value_selector_errors(self):
        self.store.put_parent_input('raw', 'not-json')
        for parent, selector, error in [
            ('raw', 'struct_value.name', TypeError),
            ('config', 'struct_value.missing', KeyError),
            ('config', 'struct_value.name.inner', TypeError),
        ]:
            with self.subTest(selector=selector, parent=parent):
                spec = _static_list_spec(selector)
                spec.parameter_list.items[0].component_input_parameter = parent
                with self.assertRaises(error):
                    OrchestratorUtils._resolve_parameter_input(
                        'values', spec, self.store
                    )

    def test_static_list_applies_parse_json_selectors(self):
        self.store.put_parent_input(
            'raw', '{"name": "first", "sizes": [3, 4], "rows": [{"id": "r0"}]}'
        )
        for selector, expected in {
            'parseJson(string_value)["name"]': 'first',
            'parseJson(string_value)["sizes"][1]': 4,
            'parseJson(string_value)["rows"][0]["id"]': 'r0',
        }.items():
            with self.subTest(selector):
                spec = _static_list_spec(selector)
                spec.parameter_list.items[0].component_input_parameter = 'raw'
                values = OrchestratorUtils._resolve_parameter_input(
                    'values', spec, self.store
                )
                self.assertEqual(values, [expected])

    def test_static_list_propagates_parse_json_selector_errors(self):
        self.store.put_parent_input('bad', 'not-json')
        self.store.put_parent_input('raw', '{"name": "first", "sizes": [3]}')
        self.store.put_parent_input('infinity', '{"size": -Infinity}')
        self.store.put_parent_input('nan', float('nan'))
        self.store.put_parent_input('inf', float('inf'))
        for parent, selector, error in [
            ('nan', 'parseJson(string_value)', ValueError),
            ('inf', 'parseJson(string_value)', ValueError),
            ('bad', 'parseJson(string_value)["name"]', ValueError),
            ('infinity', 'parseJson(string_value)["size"]', ValueError),
            ('raw', 'parseJson(string_value)["missing"]', KeyError),
            ('raw', 'parseJson(string_value)["sizes"][5]', IndexError),
            ('raw', 'parseJson(string_value)["name"][0]', TypeError),
            ('raw', 'parseJson(string_value)["sizes"]["a"]', TypeError),
            ('raw', 'string_value.size()', ValueError),
            ('raw', r'parseJson(string_value)["\u0061"]', ValueError),
            ('raw', 'parseJson(string_value)["sizes"][\u0660]', ValueError),
            ('raw', 'parseJson(string_value)["na\nme"]', ValueError),
        ]:
            with self.subTest(selector=selector, parent=parent):
                spec = _static_list_spec(selector)
                spec.parameter_list.items[0].component_input_parameter = parent
                with self.assertRaises(error):
                    OrchestratorUtils._resolve_parameter_input(
                        'values', spec, self.store
                    )

    # The cases below match the backend's CEL evaluator
    # (backend/src/v2/expression/expression.go) for the same input and selector.

    def test_struct_value_does_not_decode_json_strings(self):
        self.store.put_parent_input('raw', '{"name": "ok"}')
        self.assertEqual(
            OrchestratorUtils._resolve_parameter_input(
                'values',
                _static_list_spec('parseJson(string_value)["name"]', 'raw'),
                self.store,
            ),
            ['ok'],
        )
        with self.assertRaisesRegex(TypeError, 'requires a struct value'):
            OrchestratorUtils._resolve_parameter_input(
                'values',
                _static_list_spec('struct_value.name', 'raw'),
                self.store,
            )

    def test_parse_json_rejects_numbers_outside_float64_range(self):
        for document in [
            '{"name": "ok", "n": 1e400}',
            '{"name": "ok", "n": -1E400}',
            '{"name": "ok", "n": ' + '9' * 400 + '}',
            '{"name": "ok", "a": [1, 1e999]}',
        ]:
            with self.subTest(document=document[:30]):
                self.store.put_parent_input('raw', document)
                with self.assertRaisesRegex(ValueError, 'float64 range'):
                    OrchestratorUtils._resolve_parameter_input(
                        'values',
                        _static_list_spec(
                            'parseJson(string_value)["name"]', 'raw'
                        ),
                        self.store,
                    )

    def test_static_list_rejects_null_values(self):
        self.store.put_parent_input('raw', '{"z": null}')
        self.store.put_parent_input('struct', {'z': None})
        self.store.put_parent_input('unset', None)
        for parent, selector in [
            ('raw', 'parseJson(string_value)["z"]'),
            ('struct', 'struct_value.z'),
            ('unset', ''),
        ]:
            with self.subTest(parent=parent, selector=selector):
                with self.assertRaisesRegex(ValueError, 'null'):
                    OrchestratorUtils._resolve_parameter_input(
                        'values',
                        _static_list_spec(selector, parent),
                        self.store,
                    )
        with self.assertRaisesRegex(ValueError, 'null'):
            OrchestratorUtils._apply_strict_selector(
                None, 'parseJson(string_value)'
            )
        null_constant = _static_list_spec('struct_value.name')
        null_constant.parameter_list.items.add().constant.null_value = 0
        with self.assertRaisesRegex(ValueError, 'item 1 .* must not be null'):
            OrchestratorUtils._resolve_parameter_list(
                'values', null_constant, self.store
            )

    def test_struct_value_field_paths_follow_cel_identifiers(self):
        self.store.put_parent_input(
            'fields', {'if': 'ok', 'a-b': 1, 'in': 2, '1a': 3}
        )
        self.assertEqual(
            OrchestratorUtils._resolve_parameter_input(
                'values',
                _static_list_spec('struct_value.if', 'fields'),
                self.store,
            ),
            ['ok'],
        )
        for selector in [
            'struct_value.a-b',
            'struct_value.in',
            'struct_value.1a',
            'struct_value.',
        ]:
            with self.subTest(selector):
                with self.assertRaisesRegex(ValueError, 'Invalid field path'):
                    OrchestratorUtils._resolve_parameter_input(
                        'values',
                        _static_list_spec(selector, 'fields'),
                        self.store,
                    )

    def test_loop_items_apply_selectors_strictly(self):
        self.store.put_parent_input('outer', {'children': ['c1']})
        self.store.put_parent_input('other', {'other': ['z']})
        spec = pipeline_spec_pb2.TaskInputsSpec.InputParameterSpec()
        spec.parameter_expression_selector = (
            'parseJson(string_value)["children"]'
        )
        spec.component_input_parameter = 'outer'
        self.assertEqual(
            OrchestratorUtils._resolve_parameter_input_strictly(
                'items', spec, self.store
            ),
            ['c1'],
        )
        spec.component_input_parameter = 'other'
        with self.assertRaises(KeyError):
            OrchestratorUtils._resolve_parameter_input_strictly(
                'items', spec, self.store
            )

    def test_loop_items_follow_backend_get_items(self):
        for items, expected in [
            (['a', 'b'], ['a', 'b']),
            ('["a", "b"]', ['a', 'b']),
            ('{"a": 1}', []),
            ('["\\ud83d\\ude00"]', ['\U0001f600']),
        ]:
            with self.subTest(items=items):
                self.assertEqual(
                    OrchestratorUtils._iterable_loop_items(items), expected
                )
        # Loop items from a string are decoded with protojson, which rejects
        # unpaired surrogates and duplicate keys.
        for items in [
            {'k1': 1},
            'not-json',
            3,
            '["\\ud800"]',
            '["\\udc00x"]',
            '[{"\\ud800": 1}]',
            '[{"a": 1, "a": 2}]',
        ]:
            with self.subTest(items=items):
                with self.assertRaises(ValueError):
                    OrchestratorUtils._iterable_loop_items(items)

    def test_loop_items_from_strings_round_integers_like_float64(self):
        for items, expected in [
            ('[9007199254740992]', [9007199254740992]),
            ('[9007199254740993]', [9007199254740992.0]),
            ('[-9007199254740993]', [-9007199254740992.0]),
            ('[9007199254740995]', [9007199254740996.0]),
            ('[{"n": 9007199254740993}]', [{'n': 9007199254740992.0}]),
        ]:
            with self.subTest(items=items):
                self.assertEqual(
                    repr(OrchestratorUtils._iterable_loop_items(items)),
                    repr(expected),
                )

    def test_selections_round_integers_like_float64(self):
        for value, selector, expected in [
            ('{"n": 9007199254740992}', '["n"]', 9007199254740992),
            ('{"n": 9007199254740993}', '["n"]', 9007199254740992.0),
            ('{"n": -9007199254740993}', '["n"]', -9007199254740992.0),
            ('{"n": 9007199254740995}', '["n"]', 9007199254740996.0),
            ('{"n": [9007199254740993]}', '["n"]', [9007199254740992.0]),
            ({'n': 9007199254740993}, '["n"]', 9007199254740992.0),
            ([9007199254740993], '[0]', 9007199254740992.0),
        ]:
            with self.subTest(value=value, selector=selector):
                self.assertEqual(
                    repr(
                        OrchestratorUtils._apply_strict_selector(
                            value, f'parseJson(string_value){selector}'
                        )
                    ),
                    repr(expected),
                )
        self.assertEqual(
            repr(
                OrchestratorUtils._apply_strict_selector(
                    {'n': 9007199254740993}, 'struct_value.n'
                )
            ),
            repr(9007199254740992.0),
        )

    def test_parse_json_replaces_unpaired_surrogates(self):
        for document, key, expected in [
            ('{"s": "\\ud800"}', 's', '\ufffd'),
            ('{"s": "\\udc00x"}', 's', '\ufffdx'),
            ('{"s": "\\ud800\\ud800\\udc00"}', 's', '\ufffd\U00010000'),
            ('{"s": "\\ud83d\\ude00"}', 's', '\U0001f600'),
            ('{"\\ud800": 1}', '\ufffd', 1),
            ('{"\\ud800": 1, "\\udbff": 2, "\\ud800": 3}', '\ufffd', 3),
            ('{"a": 1, "a": 2}', 'a', 2),
        ]:
            with self.subTest(document=document):
                self.assertEqual(
                    OrchestratorUtils._apply_strict_selector(
                        document, f'parseJson(string_value)["{key}"]'
                    ),
                    expected,
                )

    def test_strict_resolution_rejects_outer_selector_on_static_list(self):
        self.store.put_parent_input('raw', '["a"]')
        spec = _static_list_spec('', 'raw')
        spec.parameter_expression_selector = 'parseJson(string_value)[0]'
        with self.assertRaisesRegex(ValueError, 'outer parameter expression'):
            OrchestratorUtils._resolve_parameter_input_strictly(
                'items', spec, self.store
            )

    def test_static_lists_follow_backend_validation(self):
        empty = pipeline_spec_pb2.TaskInputsSpec.InputParameterSpec()
        empty.parameter_list.SetInParent()
        constants_only = pipeline_spec_pb2.TaskInputsSpec.InputParameterSpec()
        constants_only.parameter_list.items.add().constant.string_value = 'a'
        outer_selector = _static_list_spec('')
        outer_selector.parameter_expression_selector = 'struct_value.name'
        for label, spec, message in [
            ('empty', empty, 'at least one reference item'),
            ('constants only', constants_only, 'at least one reference item'),
            ('outer selector', outer_selector, 'outer parameter expression'),
        ]:
            with self.subTest(label):
                with self.assertRaisesRegex(ValueError, message):
                    OrchestratorUtils._resolve_parameter_input(
                        'values', spec, self.store
                    )
        empty_artifacts = pipeline_spec_pb2.TaskInputsSpec.InputArtifactSpec()
        empty_artifacts.artifact_list.SetInParent()
        with self.assertRaisesRegex(ValueError, 'at least one item'):
            OrchestratorUtils._resolve_artifact_input(
                'models', empty_artifacts, self.store
            )


class MakeTaskArgumentsTest(unittest.TestCase):
    """Task inputs resolve as the backend's resolveParameters does."""

    def setUp(self):
        self.store = io.IOStore()
        self.inputs = pipeline_spec_pb2.TaskInputsSpec()
        self.definitions = pipeline_spec_pb2.ComponentInputsSpec()

    def bind_output(
        self,
        input_name: str,
        producer_task: str,
        output_key: str = 'Output',
    ) -> None:
        output = self.inputs.parameters[input_name].task_output_parameter
        output.producer_task = producer_task
        output.output_parameter_key = output_key

    def test_selectors_fail_instead_of_passing_the_whole_value(self):
        self.store.put_parent_input('item', {'b': 1})
        self.store.put_parent_input('text', 'not-json')
        for parent in ['item', 'text']:
            with self.subTest(parent=parent):
                self.inputs.parameters['a'].CopyFrom(
                    _selected_input(parent, 'parseJson(string_value)["a"]')
                )
                with self.assertRaises((KeyError, ValueError)):
                    OrchestratorUtils.make_task_arguments(
                        self.inputs, self.store
                    )

    def test_selectors_apply_to_every_binding(self):
        self.store.put_task_output('produce', 'Output', '{"a": "x"}')
        self.bind_output('a', 'produce')
        self.inputs.parameters[
            'a'
        ].parameter_expression_selector = 'parseJson(string_value)["a"]'
        self.assertEqual(
            OrchestratorUtils.make_task_arguments(self.inputs, self.store),
            {'a': 'x'},
        )

    def test_unset_parent_inputs_follow_the_backend_null_rule(self):
        self.store.put_parent_input('item', None)
        definition = self.definitions.parameters['a']
        definition.parameter_type = _ParameterType.LIST
        self.inputs.parameters['a'].CopyFrom(
            _selected_input('item', 'parseJson(string_value)["a"]')
        )
        # An optional input takes its default, or is left out without one.
        definition.is_optional = True
        definition.default_value.list_value.values.add(string_value='fallback')
        self.assertEqual(
            OrchestratorUtils.make_task_arguments(
                self.inputs, self.store, self.definitions
            ),
            {'a': ['fallback']},
        )
        definition.ClearField('default_value')
        self.assertEqual(
            OrchestratorUtils.make_task_arguments(
                self.inputs, self.store, self.definitions
            ),
            {},
        )
        # A required input, or one without a definition, fails.
        definition.is_optional = False
        for definitions in [
            self.definitions,
            pipeline_spec_pb2.ComponentInputsSpec(),
        ]:
            with self.subTest(definitions=definitions):
                with self.assertRaisesRegex(
                    ValueError, 'Input a is required, but parent input item'
                ):
                    OrchestratorUtils.make_task_arguments(
                        self.inputs, self.store, definitions
                    )

    def test_string_inputs_receive_values_as_text(self):
        self.definitions.parameters[
            'text'
        ].parameter_type = _ParameterType.STRING
        for value, expected in [
            ('plain', 'plain'),
            (5, '5'),
            (5.0, '5'),
            (5.5, '5.5'),
            (-0.0, '-0'),
            (9007199254740993, '9007199254740992'),
            (1e21, '1000000000000000000000'),
            (1.2345678901234568e29, '123456789012345680000000000000'),
            (1e-7, '0.0000001'),
            (True, 'true'),
            ([1, 2.0, 1e21, 1e-7, 'a<b'], '[1,2,1e+21,1e-7,"a\\u003cb"]'),
            ({'b': [None], 'a': '\u2028'}, '{"a":"\\u2028","b":[null]}'),
        ]:
            with self.subTest(value=value):
                self.store.put_parent_input('value', value)
                self.inputs.parameters[
                    'text'
                ].component_input_parameter = 'value'
                self.assertEqual(
                    OrchestratorUtils.make_task_arguments(
                        self.inputs, self.store, self.definitions
                    ),
                    {'text': expected},
                )

    def test_other_inputs_require_their_type(self):
        for parameter_type, value in [
            (_ParameterType.NUMBER_INTEGER, '5'),
            (_ParameterType.NUMBER_DOUBLE, True),
            (_ParameterType.BOOLEAN, 1),
            (_ParameterType.LIST, {'a': 1}),
            (_ParameterType.STRUCT, [1]),
        ]:
            with self.subTest(parameter_type=parameter_type, value=value):
                self.definitions.parameters['x'].parameter_type = parameter_type
                self.store.put_parent_input('value', value)
                self.inputs.parameters['x'].component_input_parameter = 'value'
                with self.assertRaisesRegex(ValueError, 'type mismatch'):
                    OrchestratorUtils.make_task_arguments(
                        self.inputs, self.store, self.definitions
                    )

    def test_constants_are_not_converted(self):
        for name in ['item', 'selected']:
            self.definitions.parameters[
                name
            ].parameter_type = _ParameterType.STRING
        self.inputs.parameters['item'].runtime_value.constant.number_value = 1
        # A value selected from a constant is converted like any other.
        selected = self.inputs.parameters['selected']
        selected.runtime_value.constant.string_value = '{"a": 1}'
        selected.parameter_expression_selector = 'parseJson(string_value)["a"]'
        self.assertEqual(
            OrchestratorUtils.make_task_arguments(
                self.inputs, self.store, self.definitions
            ),
            {'item': 1, 'selected': '1'},
        )

    def test_string_inputs_ignore_the_decimal_context(self):
        self.definitions.parameters[
            'text'
        ].parameter_type = _ParameterType.STRING
        self.inputs.parameters['text'].component_input_parameter = 'value'
        for precision, value, expected in [
            (3, 1.23456, '1.23456'),
            (4, 1.23456789, '1.23456789'),
            (3, 100.0, '100'),
            (3, -0.0, '-0'),
            (3, 1e21, '1000000000000000000000'),
            (3, 1.2345678901234568e29, '123456789012345680000000000000'),
            (3, 1e-7, '0.0000001'),
        ]:
            with (
                self.subTest(precision=precision, value=value),
                decimal.localcontext() as context,
            ):
                context.prec = precision
                self.store.put_parent_input('value', value)
                self.assertEqual(
                    OrchestratorUtils.make_task_arguments(
                        self.inputs, self.store, self.definitions
                    ),
                    {'text': expected},
                )

    def test_static_artifact_list_rejects_unset_members(self):
        self.store.put_parent_input('model', None)
        self.store.put_task_output('train', 'model', 'artifact')
        models = self.inputs.artifacts['models'].artifact_list.items
        models.add().task_output_artifact.producer_task = 'train'
        models[0].task_output_artifact.output_artifact_key = 'model'
        models.add().component_input_artifact = 'model'
        self.definitions.artifacts['models'].is_optional = True
        with self.assertRaisesRegex(
            ValueError, 'Static list item 1 for artifact models resolved to'
        ):
            OrchestratorUtils.make_task_arguments(
                self.inputs, self.store, self.definitions
            )

    def test_unset_parent_artifacts_follow_the_backend_null_rule(self):
        self.store.put_parent_input('model', None)
        self.inputs.artifacts['m'].component_input_artifact = 'model'
        self.definitions.artifacts['m'].is_optional = True
        self.assertEqual(
            OrchestratorUtils.make_task_arguments(
                self.inputs, self.store, self.definitions
            ),
            {},
        )
        self.definitions.artifacts['m'].is_optional = False
        for definitions in [
            self.definitions,
            pipeline_spec_pb2.ComponentInputsSpec(),
        ]:
            with self.subTest(definitions=definitions):
                with self.assertRaisesRegex(
                    ValueError, 'Input m is required, but parent input model'
                ):
                    OrchestratorUtils.make_task_arguments(
                        self.inputs, self.store, definitions
                    )

    def test_static_parameter_list_requires_a_list_input(self):
        self.store.put_parent_input('a', 'x')
        self.inputs.parameters['xs'].CopyFrom(_static_list_spec('', 'a'))
        with self.assertRaisesRegex(ValueError, 'no input definition'):
            OrchestratorUtils.make_task_arguments(
                self.inputs, self.store, self.definitions
            )
        self.definitions.parameters['xs'].parameter_type = _ParameterType.STRING
        with self.assertRaisesRegex(ValueError, 'requires a LIST input'):
            OrchestratorUtils.make_task_arguments(
                self.inputs, self.store, self.definitions
            )

    def test_missing_upstream_outputs_take_input_defaults(self):
        self.store.put_task_status('failed', 'FAILED')
        self.store.put_task_output('ok', 'Output', 'value')
        self.store.put_task_status('ok', 'SUCCEEDED')
        definitions = self.definitions.parameters
        definitions['scalar'].default_value.string_value = 'default'
        definitions['scalar'].is_optional = True
        definitions['optional'].is_optional = True
        definitions['empty_list'].default_value.list_value.SetInParent()
        definitions['empty_list'].is_optional = True
        definitions['list'].default_value.list_value.values.add(
            string_value='d'
        )
        definitions['list'].is_optional = True
        definitions['optional_list'].is_optional = True
        for name in ['scalar', 'optional']:
            self.bind_output(name, 'failed')
        # A skipped producer is missing its outputs too.
        self.store.put_task_status('skipped', 'SKIPPED')
        self.bind_output('skipped', 'skipped')
        definitions['skipped'].is_optional = True
        for name in ['empty_list', 'list', 'optional_list']:
            items = self.inputs.parameters[name].parameter_list.items
            for producer_task in ['ok', 'failed']:
                output = items.add().task_output_parameter
                output.producer_task = producer_task
                output.output_parameter_key = 'Output'
        self.inputs.artifacts[
            'model'
        ].task_output_artifact.producer_task = 'failed'
        self.definitions.artifacts['model'].is_optional = True
        models = self.inputs.artifacts['models'].artifact_list.items
        models.add().task_output_artifact.producer_task = 'failed'
        self.definitions.artifacts['models'].is_optional = True

        # Optional inputs without a default are left out.
        self.assertEqual(
            OrchestratorUtils.make_task_arguments(
                self.inputs,
                self.store,
                self.definitions,
                tolerate_missing_outputs=True,
            ),
            {'scalar': 'default', 'empty_list': [], 'list': ['d']},
        )

    def test_missing_upstream_outputs_fail_required_inputs(self):
        self.store.put_task_status('failed', 'FAILED')
        parameter = pipeline_spec_pb2.TaskInputsSpec()
        parameter.parameters['x'].task_output_parameter.producer_task = 'failed'
        parameter_list = pipeline_spec_pb2.TaskInputsSpec()
        parameter_list.parameters[
            'x'
        ].parameter_list.items.add().task_output_parameter.producer_task = (
            'failed'
        )
        artifact = pipeline_spec_pb2.TaskInputsSpec()
        artifact.artifacts['x'].task_output_artifact.producer_task = 'failed'
        artifact_list = pipeline_spec_pb2.TaskInputsSpec()
        artifact_list.artifacts[
            'x'
        ].artifact_list.items.add().task_output_artifact.producer_task = (
            'failed'
        )
        for label, inputs in [
            ('parameter', parameter),
            ('parameter list', parameter_list),
            ('artifact', artifact),
            ('artifact list', artifact_list),
        ]:
            with self.subTest(label):
                with self.assertRaisesRegex(
                    ValueError,
                    'Input x has no default value, and upstream task failed '
                    'did not produce output',
                ):
                    OrchestratorUtils.make_task_arguments(
                        inputs,
                        self.store,
                        self.definitions,
                        tolerate_missing_outputs=True,
                    )

    def test_outputs_missing_otherwise_are_errors(self):
        self.definitions.parameters['x'].default_value.string_value = 'd'
        self.definitions.parameters['x'].is_optional = True
        self.store.put_task_status('failed', 'FAILED')
        self.store.put_task_status('succeeded', 'SUCCEEDED')
        for producer_task, tolerate_missing_outputs in [
            # Only a task that runs after upstream failures uses defaults.
            ('failed', False),
            # A producer that succeeded without the output is an error.
            ('succeeded', True),
            # So is a producer without a recorded outcome, as the backend
            # reports a producer that is absent from the reference's scope.
            ('never-ran', True),
        ]:
            with self.subTest(producer_task=producer_task):
                self.bind_output('x', producer_task)
                with self.assertRaisesRegex(ValueError, 'Output'):
                    OrchestratorUtils.make_task_arguments(
                        self.inputs,
                        self.store,
                        self.definitions,
                        tolerate_missing_outputs=tolerate_missing_outputs,
                    )

    def test_missing_outputs_resolve_in_the_producer_scope(self):
        # A task in an enclosing pipeline has the failed producer's name.
        self.store.put_task_output('emit', 'Output', 'outer')
        self.store.put_task_status('emit', 'SUCCEEDED')
        inner = io.IOStore(parent=self.store)
        inner.put_task_status('emit', 'FAILED')
        self.definitions.parameters['x'].default_value.string_value = 'default'
        self.definitions.parameters['x'].is_optional = True
        self.bind_output('x', 'emit')
        self.assertEqual(
            OrchestratorUtils.make_task_arguments(
                self.inputs,
                inner,
                self.definitions,
                tolerate_missing_outputs=True,
            ),
            {'x': 'default'},
        )


class ToleratesMissingUpstreamOutputsTest(unittest.TestCase):
    """A task that runs after upstream failures uses defaults for missing
    upstream outputs.

    The backend does so once every upstream task is final, as local
    upstream tasks always are when the task runs.
    """

    def task_spec(
        self,
        dependent_tasks: List[str],
    ) -> pipeline_spec_pb2.PipelineTaskSpec:
        spec = pipeline_spec_pb2.PipelineTaskSpec()
        spec.trigger_policy.strategy = pipeline_spec_pb2.PipelineTaskSpec.TriggerPolicy.TriggerStrategy.ALL_UPSTREAM_TASKS_COMPLETED
        spec.dependent_tasks.extend(dependent_tasks)
        return spec

    def test_task_that_runs_after_upstream_failures(self):
        one_upstream_task = self.task_spec(['a'])
        one_upstream_task.inputs.parameters[
            'x'
        ].task_output_parameter.producer_task = 'a'
        several_upstream_tasks = self.task_spec(['a', 'b'])
        several_upstream_tasks.inputs.parameters[
            'xs'
        ].parameter_list.items.add().task_output_parameter.producer_task = 'a'
        several_upstream_tasks.inputs.artifacts[
            'm'
        ].task_output_artifact.producer_task = 'b'
        for label, spec in [
            ('one upstream task', one_upstream_task),
            ('several upstream tasks', several_upstream_tasks),
        ]:
            with self.subTest(label):
                self.assertTrue(
                    orchestrator_utils.tolerates_missing_upstream_outputs(spec)
                )

    def test_task_that_stops_on_upstream_failures(self):
        spec = self.task_spec(['a'])
        spec.ClearField('trigger_policy')

        self.assertFalse(
            orchestrator_utils.tolerates_missing_upstream_outputs(spec)
        )


if __name__ == '__main__':
    unittest.main()
