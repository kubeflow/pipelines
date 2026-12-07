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
"""Tests for kfpmponents.for_loop."""

import unittest

from absl.testing import parameterized

from kfp.dsl import for_loop, pipeline_channel


def name_is_loop_argument(name: str) -> bool:
    """Returns True if the given channel name looks like a loop argument.

    Either it came from a withItems loop item or withParams loop item.
    """
    return ('-' + for_loop.LOOP_ITEM_NAME_BASE) in name or (
        for_loop.LOOP_ITEM_PARAM_NAME_BASE + '-'
    ) in name


class ForLoopTest(parameterized.TestCase):
    @parameterized.parameters(
        {
            'collection_type': 'List[int]',
            'item_type': 'int',
        },
        {
            'collection_type': 'typing.List[str]',
            'item_type': 'str',
        },
        {
            'collection_type': 'typing.Tuple[  float   ]',
            'item_type': 'float',
        },
        {
            'collection_type': 'typing.Sequence[Dict[str, str]]',
            'item_type': 'Dict[str, str]',
        },
        {
            'collection_type': 'List',
            'item_type': None,
        },
    )
    def test_get_loop_item_type(self, collection_type, item_type):
        self.assertEqual(
            for_loop._get_loop_item_type(collection_type), item_type
        )

    @parameterized.parameters(
        {
            'dict_type': 'Dict[str, int]',
            'value_type': 'int',
        },
        {
            'dict_type': 'typing.Mapping[str,float]',
            'value_type': 'float',
        },
        {
            'dict_type': 'typing.Mapping[str, Dict[str, str] ]',
            'value_type': 'Dict[str, str]',
        },
        {
            'dict_type': 'dict',
            'value_type': None,
        },
    )
    def test_get_subvar_type(self, dict_type, value_type):
        self.assertEqual(for_loop._get_subvar_type(dict_type), value_type)

    @parameterized.parameters(
        {
            'item_list': [
                {'A_a': 1},
                {'A_a': 2},
            ],
            'value_type': 'Dict[str, int]',
        },
        {
            'item_list': [1, 2, 3],
            'value_type': 'int',
        },
        {
            'item_list': ['a', 'b', 'c'],
            'value_type': 'str',
        },
        {
            'item_list': [2.3, 4.5, 3.5],
            'value_type': 'float',
        },
    )
    def test_get_first_element_type(self, item_list, value_type):
        self.assertEqual(
            for_loop._get_first_element_type(item_list), value_type
        )

    @parameterized.parameters(
        {
            'channel': pipeline_channel.PipelineParameterChannel(
                name='param1',
                channel_type='List[str]',
            ),
            'expected_serialization_value': '{{channel:task=;name=param1-loop-item;type=str;}}',
        },
        {
            'channel': pipeline_channel.PipelineParameterChannel(
                name='output1',
                channel_type='List[Dict[str, str]]',
                task_name='task1',
            ),
            'expected_serialization_value': '{{channel:task=task1;name=output1-loop-item;type=Dict[str, str];}}',
        },
        {
            'channel': pipeline_channel.PipelineParameterChannel(
                name='output2',
                channel_type='List[Dict]',
                task_name='task1',
            ),
            'expected_serialization_value': '{{channel:task=task1;name=output2-loop-item;type=Dict;}}',
        },
    )
    def test_loop_parameter_argument_from_pipeline_channel(
        self, channel, expected_serialization_value
    ):
        loop_argument = for_loop.LoopParameterArgument.from_pipeline_channel(
            channel
        )
        self.assertEqual(loop_argument.items_or_pipeline_channel, channel)
        self.assertEqual(str(loop_argument), expected_serialization_value)

    @parameterized.parameters(
        {
            'channel': pipeline_channel.PipelineParameterChannel(
                name='param1',
                channel_type='String',
                task_name='task1',
            ),
        },
    )
    def test_loop_parameter_argument_from_single_pipeline_channel_raises_error(
        self, channel
    ):
        with self.assertRaisesRegex(
            ValueError,
            r'Cannot iterate over a single parameter using `dsl\.ParallelFor`\. Expected a list of parameters as argument to `items`\.',
        ):
            loop_argument = (
                for_loop.LoopParameterArgument.from_pipeline_channel(channel)
            )

    @parameterized.parameters(
        {
            'channel': pipeline_channel.PipelineArtifactChannel(
                name='param1',
                channel_type='system.Artifact@0.0.1',
                task_name='task1',
                is_artifact_list=True,
            ),
            'expected_serialization_value': '{{channel:task=task1;name=param1-loop-item;type=system.Artifact@0.0.1;}}',
        },
        {
            'channel': pipeline_channel.PipelineArtifactChannel(
                name='output1',
                channel_type='system.Dataset@0.0.1',
                task_name='task1',
                is_artifact_list=True,
            ),
            'expected_serialization_value': '{{channel:task=task1;name=output1-loop-item;type=system.Dataset@0.0.1;}}',
        },
    )
    def test_loop_artifact_argument_from_pipeline_channel(
        self, channel, expected_serialization_value
    ):
        loop_argument = for_loop.LoopArtifactArgument.from_pipeline_channel(
            channel
        )
        (self.assertEqual(loop_argument.items_or_pipeline_channel, channel),)
        self.assertEqual(str(loop_argument), expected_serialization_value)

    @parameterized.parameters(
        {
            'channel': pipeline_channel.PipelineArtifactChannel(
                name='param1',
                channel_type='system.Artifact@0.0.1',
                task_name='task1',
                is_artifact_list=False,
            ),
        },
    )
    def test_loop_artifact_argument_from_single_pipeline_channel_raises_error(
        self, channel
    ):
        with self.assertRaisesRegex(
            ValueError,
            r'Cannot iterate over a single artifact using `dsl\.ParallelFor`\. Expected a list of artifacts as argument to `items`\.',
        ):
            loop_argument = for_loop.LoopArtifactArgument.from_pipeline_channel(
                channel
            )

    @parameterized.parameters(
        {
            'raw_items': ['a', 'b', 'c'],
            'name_code': '1',
            'expected_serialization_value': '{{channel:task=;name=loop-item-param-1;type=str;}}',
        },
        {
            'raw_items': [
                {'A_a': 1},
                {'A_a': 2},
            ],
            'name_code': '2',
            'expected_serialization_value': '{{channel:task=;name=loop-item-param-2;type=Dict[str, int];}}',
        },
    )
    def test_loop_argument_from_raw_items(
        self, raw_items, name_code, expected_serialization_value
    ):
        loop_argument = for_loop.LoopParameterArgument.from_raw_items(
            raw_items, name_code
        )
        self.assertEqual(loop_argument.items_or_pipeline_channel, raw_items)
        self.assertEqual(str(loop_argument), expected_serialization_value)

    @parameterized.parameters(
        {'name': 'abc-loop-item', 'expected_result': True},
        {'name': 'abc-loop-item-subvar-a', 'expected_result': True},
        {'name': 'loop-item-param-1', 'expected_result': True},
        {'name': 'loop-item-param-1-subvar-a', 'expected_result': True},
        {'name': 'param1', 'expected_result': False},
    )
    def test_name_is_loop_argument(self, name, expected_result):
        self.assertEqual(name_is_loop_argument(name), expected_result)

    @parameterized.parameters(
        {'subvar_name': 'a', 'valid': True},
        {'subvar_name': 'A_a', 'valid': True},
        {'subvar_name': 'a0', 'valid': True},
        {'subvar_name': 'a-b', 'valid': False},
        {'subvar_name': '0', 'valid': False},
        {'subvar_name': 'a#', 'valid': False},
    )
    def test_create_loop_argument_varaible(self, subvar_name, valid):
        loop_argument = for_loop.LoopParameterArgument.from_pipeline_channel(
            pipeline_channel.PipelineParameterChannel(
                name='param1',
                channel_type='List[Dict[str, str]]',
            )
        )
        if valid:
            loop_arg_var = for_loop.LoopArgumentVariable(
                loop_argument=loop_argument,
                subvar_name=subvar_name,
            )
            self.assertEqual(loop_arg_var.loop_argument, loop_argument)
            self.assertEqual(loop_arg_var.subvar_name, subvar_name)
        else:
            with self.assertRaisesRegex(
                ValueError, 'Tried to create subvariable'
            ):
                for_loop.LoopArgumentVariable(
                    loop_argument=loop_argument,
                    subvar_name=subvar_name,
                )

    @parameterized.parameters(
        {
            'raw_items': [{'count': 1, 'label': 'a'}],
            'subvar_name': 'count',
            'expected_type': 'int',
        },
        {
            'raw_items': [{'count': 1, 'label': 'a'}],
            'subvar_name': 'label',
            'expected_type': 'str',
        },
        {
            # Key order must not matter: each field keeps its own type.
            'raw_items': [{'label': 'a', 'count': 1}],
            'subvar_name': 'count',
            'expected_type': 'int',
        },
        {
            'raw_items': [{'a': 1, 'b': 'p', 'c': 1.5, 'd': True}],
            'subvar_name': 'b',
            'expected_type': 'str',
        },
        {
            'raw_items': [{'a': 1, 'b': 'p', 'c': 1.5, 'd': True}],
            'subvar_name': 'c',
            'expected_type': 'float',
        },
        {
            'raw_items': [{'a': 1, 'b': 'p', 'c': 1.5, 'd': True}],
            'subvar_name': 'd',
            'expected_type': 'bool',
        },
    )
    def test_loop_argument_variable_types_each_field_from_own_value(
        self, raw_items, subvar_name, expected_type
    ):
        """Each field of a literal dict loop item gets its own value's type."""
        loop_argument = for_loop.LoopParameterArgument.from_raw_items(
            raw_items, name_code='1'
        )
        subvar = getattr(loop_argument, subvar_name)
        self.assertEqual(subvar.channel_type, expected_type)

    def test_loop_argument_variable_unknown_key_falls_back_to_item_type(self):
        loop_argument = for_loop.LoopParameterArgument.from_raw_items(
            [{'a': 1, 'b': 'x'}], name_code='1'
        )
        # 'extra' is not a key of the first item, so the subvariable keeps
        # the previous behavior: the first field's value type.
        subvar = loop_argument.extra
        self.assertEqual(subvar.channel_type, 'int')

    def test_loop_argument_variable_from_channel_keeps_declared_value_type(
        self,
    ):
        # Loops over a task output keep using the declared List[Dict[str, T]]
        # value type for every field.
        loop_argument = for_loop.LoopParameterArgument.from_pipeline_channel(
            pipeline_channel.PipelineParameterChannel(
                name='output1',
                channel_type='List[Dict[str, int]]',
                task_name='task1',
            )
        )
        self.assertEqual(loop_argument.count.channel_type, 'int')

    def test_from_raw_items_empty_dict_raises(self):
        """Tests that an empty dict in raw items raises a ValueError."""
        with self.assertRaisesRegex(
            ValueError, r'Dictionary items in ParallelFor cannot be empty\.'
        ):
            for_loop.LoopParameterArgument.from_raw_items([{}], name_code='1')

    def test_from_raw_items_empty_first_dict_raises(self):
        """Tests that an empty first dict raises a ValueError."""
        items = [{}, {'a': 1}]
        with self.assertRaisesRegex(
            ValueError, r'Dictionary items in ParallelFor cannot be empty\.'
        ):
            for_loop.LoopParameterArgument.from_raw_items(items, name_code='1')

    @parameterized.parameters(
        'name',
        'task_name',
        'channel_type',
        'full_name',
        'pattern',
        'task',
        'items_or_pipeline_channel',
    )
    def test_from_raw_items_reserved_dict_key_raises(self, key):
        with self.assertRaisesRegex(
            ValueError,
            rf"ParallelFor item key '{key}' is reserved.*Rename the key",
        ):
            for_loop.LoopParameterArgument.from_raw_items(
                [{key: 'v', 'other': 'w'}], name_code='1'
            )

    @parameterized.parameters('value', 'pipeline', 'items', 'type')
    def test_from_raw_items_keys_that_shadow_harmless_attributes_still_work(
        self, key
    ):
        loop_argument = for_loop.LoopParameterArgument.from_raw_items(
            [{key: 'v'}], name_code='1'
        )
        subvar = getattr(loop_argument, key)
        self.assertIsInstance(subvar, for_loop.LoopArgumentVariable)
        self.assertEqual(subvar.subvar_name, key)
        self.assertEqual(loop_argument.name, 'loop-item-param-1')


if __name__ == '__main__':
    unittest.main()
