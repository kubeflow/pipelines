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

import unittest

from kfp.local import io
from kfp.local.orchestrator.orchestrator_utils import OrchestratorUtils
from kfp.pipeline_spec import pipeline_spec_pb2


def _static_list_spec(
    selector: str,
    parent: str = 'config',
) -> pipeline_spec_pb2.TaskInputsSpec.InputParameterSpec:
    spec = pipeline_spec_pb2.TaskInputsSpec.InputParameterSpec()
    item = spec.parameter_list.items.add()
    item.component_input_parameter = parent
    item.parameter_expression_selector = selector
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
        for parent, selector, error in [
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
        ]:
            with self.subTest(items=items):
                self.assertEqual(
                    OrchestratorUtils._iterable_loop_items(items), expected
                )
        for items in [{'k1': 1}, 'not-json', 3]:
            with self.subTest(items=items):
                with self.assertRaises(ValueError):
                    OrchestratorUtils._iterable_loop_items(items)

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


if __name__ == '__main__':
    unittest.main()
