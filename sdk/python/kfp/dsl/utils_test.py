# Copyright 2020 The Kubeflow Authors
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
"""Tests for kfp.dsl.utils."""

import unittest

from absl.testing import parameterized

from kfp.dsl import utils


class UtilsTest(parameterized.TestCase):
    @parameterized.parameters(
        {
            'original': 'name',
            'expected': 'name',
        },
        {
            'original': ' Some name',
            'expected': 'some-name',
        },
        {
            'original': 'name_123*',
            'expected': 'name-123',
        },
    )
    def test_maybe_rename_for_k8s(self, original, expected):
        self.assertEqual(utils.maybe_rename_for_k8s(original), expected)

    def test_sanitize_component_name(self):
        self.assertEqual(
            'comp-my-component', utils.sanitize_component_name('My component')
        )

    def test_sanitize_executor_label(self):
        self.assertEqual(
            'exec-my-component', utils.sanitize_executor_label('My component')
        )

    def test_sanitize_task_name(self):
        self.assertEqual(
            'my-component-1', utils.sanitize_task_name('My component 1')
        )

    @parameterized.parameters(
        {
            'name': 'some-name',
            'collection': [],
            'delimiter': '-',
            'expected': 'some-name',
        },
        {
            'name': 'some-name',
            'collection': ['some-name'],
            'delimiter': '+',
            'expected': 'some-name+2',
        },
        {
            'name': 'some-name',
            'collection': ['some-name', 'some-name-2'],
            'delimiter': '-',
            'expected': 'some-name-3',
        },
        {
            'name': 'some-name-2',
            'collection': ['some-name', 'some-name-2'],
            'delimiter': '-',
            'expected': 'some-name-2-2',
        },
    )
    def test_make_name_unique_by_adding_index(
        self, name, collection, delimiter, expected
    ):
        self.assertEqual(
            expected,
            utils.make_name_unique_by_adding_index(
                name=name,
                collection=collection,
                delimiter=delimiter,
            ),
        )

    @parameterized.parameters(
        {
            'pipeline_name': 'my-pipeline',
            'is_valid': True,
        },
        {
            'pipeline_name': 'p' * 128,
            'is_valid': True,
        },
        {
            'pipeline_name': 'p' * 129,
            'is_valid': False,
        },
        {
            'pipeline_name': 'my-pipeline\n',
            'is_valid': False,
        },
        {
            'pipeline_name': 'p' * 128 + '\n',
            'is_valid': False,
        },
        {
            'pipeline_name': 'my_pipeline',
            'is_valid': False,
        },
        {
            'pipeline_name': '-my-pipeline',
            'is_valid': False,
        },
        {
            'pipeline_name': 'My pipeline',
            'is_valid': False,
        },
    )
    def test_validate_pipeline_name(self, pipeline_name, is_valid):

        if is_valid:
            utils.validate_pipeline_name(pipeline_name)
        else:
            with self.assertRaisesRegex(ValueError, 'Invalid pipeline name: '):
                utils.validate_pipeline_name(pipeline_name)


class NormalizeResourceQuantityTest(parameterized.TestCase):
    # Every value here was checked against
    # k8s.io/apimachinery/pkg/api/resource.ParseQuantity, which is what the KFP
    # driver runs before it builds the pod spec.
    @parameterized.parameters(
        '1',
        '1000',
        '0',
        '1.5',
        '0.5',
        '.5',
        '1.',
        '+1',
        '512Mi',
        '1.5Gi',
        '1.25Gi',
        '2.5G',
        '2.5Ti',
        '1Ki',
        '1Ei',
        '1E',
        '1P',
        '1Pi',
        '1T',
        '1Ti',
        '1M',
        '1G',
        '100k',
        '500m',
        '1n',
        '1u',
        '1e3',
        '1E3',
        '1e-3',
        '1.5e3',
    )
    def test_accepts_kubernetes_quantity(self, value):
        self.assertEqual(utils.normalize_resource_quantity(value), value)

    @parameterized.parameters(
        {'value': '6K', 'expected': '6k'},
        {'value': '1.5K', 'expected': '1.5k'},
    )
    def test_rewrites_legacy_kilo_suffix(self, value, expected):
        self.assertEqual(utils.normalize_resource_quantity(value), expected)

    @parameterized.parameters(
        '',
        'Gi',
        'abc',
        '1gi',
        '1KI',
        '1GB',
        '1B',
        '1Mib',
        '512 Mi',
        '1..5Gi',
        '1,5Gi',
        '-1',
        '-10Gi',
        '1Ki3',
        '1e',
        '0x10',
        '.',
        None,
        10,
    )
    def test_rejects_non_quantity(self, value):
        self.assertIsNone(utils.normalize_resource_quantity(value))


if __name__ == '__main__':
    unittest.main()
