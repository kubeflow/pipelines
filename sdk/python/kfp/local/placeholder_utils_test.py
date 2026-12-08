# Copyright 2023 The Kubeflow Authors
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
"""Tests for placeholder_utils.py."""

import json
import os
import tempfile
import unittest
from typing import List, Optional

from absl.testing import parameterized
from google.protobuf import json_format

from kfp.dsl import constants as dsl_constants
from kfp.local import placeholder_utils
from kfp.pipeline_spec import pipeline_spec_pb2

executor_input = pipeline_spec_pb2.ExecutorInput()
json_format.ParseDict(
    {
        'inputs': {
            'parameterValues': {
                'boolean': False,
                'dictionary': {'foo': 'bar'},
            },
            'artifacts': {
                'in_a': {
                    'artifacts': [
                        {
                            'name': 'in_a',
                            'type': {
                                'schemaTitle': 'system.Dataset',
                                'schemaVersion': '0.0.1',
                            },
                            'uri': '/foo/bar/my-pipeline-2023-10-10-13-32-59-420710/upstream-comp/in_a',
                            'metadata': {'foo': {'bar': 'baz'}},
                        }
                    ]
                }
            },
        },
        'outputs': {
            'parameters': {
                'Output': {
                    'outputFile': '/foo/bar/my-pipeline-2023-10-10-13-32-59-420710/comp/Output'
                }
            },
            'artifacts': {
                'out_a': {
                    'artifacts': [
                        {
                            'name': 'out_a',
                            'type': {
                                'schemaTitle': 'system.Dataset',
                                'schemaVersion': '0.0.1',
                            },
                            'uri': '/foo/bar/my-pipeline-2023-10-10-13-32-59-420710/comp/out_a',
                            # include metadata on outputs since it allows us to
                            # test the placeholder
                            # "{{$.outputs.artifacts[''out_a''].metadata[''foo'']}}"
                            # for comprehensive testing, but in practice metadata
                            # will never be set on output artifacts since they
                            # haven't been created yet
                            'metadata': {'foo': {'bar': 'baz'}},
                        }
                    ]
                }
            },
            'outputFile': '/foo/bar/my-pipeline-2023-10-10-13-32-59-420710/comp/executor_output.json',
        },
    },
    executor_input,
)

EXECUTOR_INPUT_DICT = json_format.MessageToDict(executor_input)


class TestReplacePlaceholders(unittest.TestCase):
    # most of the logic is tested in TestReplacePlaceholderForElement, so this is just a basic test to invoke the code and make sure the placeholder resolution is applied correctly to every element in the list

    def test(self):
        full_command = [
            'echo',
            'something before the placeholder {{$}}',
            'something else',
            '{{$.outputs.output_file}}',
        ]
        actual = placeholder_utils.replace_placeholders(
            full_command=full_command,
            executor_input_dict=EXECUTOR_INPUT_DICT,
            pipeline_resource_name='my-pipeline-2023-10-10-13-32-59-420710',
            task_resource_name='comp',
            pipeline_root='/foo/bar/my-pipeline-2023-10-10-13-32-59-420710',
            unique_pipeline_id=placeholder_utils.make_random_id(),
        )
        expected = [
            'echo',
            f'something before the placeholder {json.dumps(EXECUTOR_INPUT_DICT)}',
            'something else',
            '/foo/bar/my-pipeline-2023-10-10-13-32-59-420710/comp/executor_output.json',
        ]
        self.assertEqual(actual, expected)


class TestResolveIndividualPlaceholder(parameterized.TestCase):
    # TODO: consider supporting JSON escape
    # TODO: update when output lists of artifacts are supported
    @parameterized.parameters(
        [
            (
                '{{$}}',
                json.dumps(EXECUTOR_INPUT_DICT),
            ),
            (
                '{{$.outputs.output_file}}',
                '/foo/bar/my-pipeline-2023-10-10-13-32-59-420710/comp/executor_output.json',
            ),
            (
                '{{$.outputMetadataUri}}',
                '/foo/bar/my-pipeline-2023-10-10-13-32-59-420710/comp/executor_output.json',
            ),
            (
                '{{$.pipeline_job_name}}',
                'my-pipeline-2023-10-10-13-32-59-420710',
            ),
            (
                '{{$.pipeline_job_uuid}}',
                '123456789',
            ),
            (
                '{{$.pipeline_task_name}}',
                'comp',
            ),
            (
                '{{$.pipeline_task_uuid}}',
                '987654321',
            ),
            (
                '{{$.pipeline_root}}',
                '/foo/bar/my-pipeline-2023-10-10-13-32-59-420710',
            ),
        ]
    )
    def test_constant_placeholders(self, element: str, expected: str):
        actual = placeholder_utils.resolve_individual_placeholder(
            element=element,
            executor_input_dict=EXECUTOR_INPUT_DICT,
            pipeline_resource_name='my-pipeline-2023-10-10-13-32-59-420710',
            task_resource_name='comp',
            pipeline_root='/foo/bar/my-pipeline-2023-10-10-13-32-59-420710',
            pipeline_job_id='123456789',
            pipeline_task_id='987654321',
        )
        self.assertEqual(actual, expected)

    @parameterized.parameters(
        [
            (
                '{{$}}invalidjson',
                json.dumps(EXECUTOR_INPUT_DICT) + 'invalidjson',
            ),
            (
                '{{$.pipeline_job_name}}/{{$.pipeline_task_name}}',
                'my-pipeline-2023-10-10-13-32-59-420710/comp',
            ),
            (
                '{{$.pipeline_root}}/foo/bar',
                '/foo/bar/my-pipeline-2023-10-10-13-32-59-420710/foo/bar',
            ),
        ]
    )
    def test_concatenated_placeholders_resolve(
        self, element: str, expected: str
    ):
        actual = placeholder_utils.resolve_individual_placeholder(
            element=element,
            executor_input_dict=EXECUTOR_INPUT_DICT,
            pipeline_resource_name='my-pipeline-2023-10-10-13-32-59-420710',
            task_resource_name='comp',
            pipeline_root='/foo/bar/my-pipeline-2023-10-10-13-32-59-420710',
            pipeline_job_id='123456789',
            pipeline_task_id='987654321',
        )
        self.assertEqual(actual, expected)

    @parameterized.parameters(
        [
            (
                "{{$.inputs.parameters[''boolean'']}}",
                json.dumps(False),
            ),
            (
                "{{$.inputs.parameters[''not_present'']}}",
                json.dumps(None),
            ),
            (
                "{{$.outputs.artifacts[''out_a''].metadata}}",
                json.dumps({'foo': {'bar': 'baz'}}),
            ),
            (
                "{{$.outputs.parameters[''Output''].output_file}}",
                '/foo/bar/my-pipeline-2023-10-10-13-32-59-420710/comp/Output',
            ),
            (
                "{{$.outputs.artifacts[''out_a''].uri}}",
                '/foo/bar/my-pipeline-2023-10-10-13-32-59-420710/comp/out_a',
            ),
            (
                "{{$.outputs.artifacts[''out_a''].path}}",
                '/foo/bar/my-pipeline-2023-10-10-13-32-59-420710/comp/out_a',
            ),
            (
                "{{$.outputs.artifacts[''out_a''].metadata[''foo'']}}",
                json.dumps({'bar': 'baz'}),
            ),
            (
                "{{$.inputs.artifacts[''in_a''].metadata}}",
                json.dumps({'foo': {'bar': 'baz'}}),
            ),
            (
                "{{$.inputs.artifacts[''in_a''].uri}}",
                '/foo/bar/my-pipeline-2023-10-10-13-32-59-420710/upstream-comp/in_a',
            ),
            (
                "{{$.inputs.artifacts[''in_a''].path}}",
                '/foo/bar/my-pipeline-2023-10-10-13-32-59-420710/upstream-comp/in_a',
            ),
            (
                "{{$.inputs.artifacts[''in_a''].metadata[''foo'']}}",
                json.dumps({'bar': 'baz'}),
            ),
        ]
    )
    def test_io_placeholders(self, element: str, expected: str):
        actual = placeholder_utils.resolve_individual_placeholder(
            element=element,
            executor_input_dict=EXECUTOR_INPUT_DICT,
            pipeline_resource_name='my-pipeline-2023-10-10-13-32-59-420710',
            task_resource_name='comp',
            pipeline_root='/foo/bar/my-pipeline-2023-10-10-13-32-59-420710',
            pipeline_job_id='123456789',
            pipeline_task_id='987654321',
        )
        self.assertEqual(actual, expected)

    @parameterized.parameters(
        [
            (
                "my-prefix-{{$.inputs.parameters[''boolean'']}}-suffix",
                'my-prefix-false-suffix',
            ),
            (
                "--param={{$.inputs.parameters[''not_present'']}}",
                '--param=null',
            ),
            (
                "prefix{{$.outputs.parameters[''Output''].output_file}}/suffix",
                'prefix/foo/bar/my-pipeline-2023-10-10-13-32-59-420710/comp/Output/suffix',
            ),
            (
                "prefix{{$.inputs.parameters[''dictionary'']}}suffix",
                'prefix{"foo": "bar"}suffix',
            ),
        ]
    )
    def test_io_placeholder_with_string_concat(
        self, element: str, expected: str
    ):
        actual = placeholder_utils.resolve_individual_placeholder(
            element=element,
            executor_input_dict=EXECUTOR_INPUT_DICT,
            pipeline_resource_name='my-pipeline-2023-10-10-13-32-59-420710',
            task_resource_name='comp',
            pipeline_root='/foo/bar/my-pipeline-2023-10-10-13-32-59-420710',
            pipeline_job_id='123456789',
            pipeline_task_id='987654321',
        )
        self.assertEqual(actual, expected)


class TestGetValueUsingPath(unittest.TestCase):
    def test_valid_path(self):
        actual = placeholder_utils.get_value_using_path(
            {'a': {'b': {'c': 10}}},
            ['a', 'b', 'c'],
        )
        expected = 10
        self.assertEqual(actual, expected)

    def test_invalid_path(self):
        actual = placeholder_utils.get_value_using_path(
            {'a': {'b': {'c': 10}}},
            ['a', 'x'],
        )
        self.assertIsNone(actual)

    def test_empty_path(self):
        with self.assertRaisesRegex(ValueError, r'path cannot be empty\.'):
            placeholder_utils.get_value_using_path({'a': 20}, [])


class TestResolveStructPlaceholders(parameterized.TestCase):
    @parameterized.parameters(
        [
            (
                """{"Concat": ["a", "b", "c"]}""",
                [],
                'abc',
            ),
            (
                """{"Concat": ["prefix", "-", "{{$.outputs.artifacts[''x''].uri}}"]}""",
                [],
                "prefix-{{$.outputs.artifacts[''x''].uri}}",
            ),
            (
                """{"Concat": ["a", {"Concat": ["b", "c"]}]}""",
                [],
                'abc',
            ),
            (
                """{"IfPresent": {"InputName": "x", "Then": ["foo"], "Else": ["bar"]}}""",
                [],
                ['bar'],
            ),
            (
                """{"IfPresent": {"InputName": "x", "Then": ["foo"], "Else": ["bar"]}}""",
                ['x'],
                ['foo'],
            ),
            (
                """{"Concat": ["a", {"Concat": ["b", {"Concat": ["c", "{{$.inputs.parameters[''input2'']}}"]}]}]}""",
                [],
                "abc{{$.inputs.parameters[''input2'']}}",
            ),
            (
                """{"Concat": ["a", {"Concat": ["b", {"IfPresent": {"InputName": "foo", "Then": "c", "Else": "d"}}]}]}""",
                [],
                'abd',
            ),
            (
                """{"Concat": ["--flag", {"Concat": ["=", {"IfPresent": {"InputName": "x", "Then": "thing", "Else": "otherwise"}}]}]}""",
                ['x'],
                '--flag=thing',
            ),
            (
                """{"Concat": ["a", {"IfPresent": {"InputName": "foo", "Then": {"Concat": ["--", "flag", "{{$.inputs.artifacts['input2'].path}}"]}, "Else": "b"}}, "c"]}""",
                [],
                'abc',
            ),
            (
                """{"Concat": ["--flag", {"IfPresent": {"InputName": "foo", "Then": {"Concat": ["=", "{{$.inputs.artifacts['input2'].path}}"]}, "Else": "b"}}, "-suffix"]}""",
                ['foo'],
                "--flag={{$.inputs.artifacts['input2'].path}}-suffix",
            ),
            (
                """{"Concat": ["a-", {"IfPresent": {"InputName": "foo", "Then": {"Concat": ["--", "flag"]}, "Else": "{{$.inputs.artifacts['input2'].path}}"}}, "-c"]}""",
                [],
                "a-{{$.inputs.artifacts['input2'].path}}-c",
            ),
            (
                """{"Concat": ["--", {"IfPresent": {"InputName": "foo", "Then": {"Concat": ["flag"]}, "Else": "{{$.inputs.artifacts['input2'].path}}"}}, "=c"]}""",
                ['foo'],
                '--flag=c',
            ),
            (
                """{"Concat": ["--", {"IfPresent": {"InputName": "foo", "Then": {"Concat": ["flag"]}}}, "=c"]}""",
                ['foo'],
                '--flag=c',
            ),
            (
                """{"Concat": ["--flag", {"IfPresent": {"InputName": "foo", "Then": {"Concat": ["=", "other", "_val"]}}}, "=foo"]}""",
                [],
                '--flag=foo',
            ),
            (
                """{"IfPresent": {"InputName": "foo", "Then": {"Concat": ["--", "flag"]}}}""",
                ['foo'],
                '--flag',
            ),
            (
                """{"IfPresent": {"InputName": "foo", "Then": {"Concat": ["--", "flag"]}}}""",
                [],
                None,
            ),
        ]
    )
    def test(
        self,
        placeholder: str,
        provided_inputs: List[str],
        expected: Optional[None],
    ):
        actual = placeholder_utils.resolve_struct_placeholders(
            placeholder,
            provided_inputs,
        )
        self.assertEqual(actual, expected)


class TestResolveSelfReferencesInExecutorInput(unittest.TestCase):
    def test_simple(self):
        executor_input_dict = {
            'inputs': {
                'parameterValues': {
                    'pipelinechannel--identity-Output': 'foo',
                    'string': "{{$.inputs.parameters['pipelinechannel--identity-Output']}}-bar",
                }
            },
            'outputs': {
                'outputFile': '/foo/bar/my-pipeline-2024-01-26-12-26-24-162075/echo/executor_output.json'
            },
        }
        expected = {
            'inputs': {
                'parameterValues': {
                    'pipelinechannel--identity-Output': 'foo',
                    'string': 'foo-bar',
                }
            },
            'outputs': {
                'outputFile': '/foo/bar/my-pipeline-2024-01-26-12-26-24-162075/echo/executor_output.json'
            },
        }
        actual = placeholder_utils.resolve_self_references_in_executor_input(
            executor_input_dict,
            pipeline_resource_name='my-pipeline-2024-01-26-12-26-24-162075',
            task_resource_name='echo',
            pipeline_root='/foo/bar/my-pipeline-2024-01-26-12-26-24-162075',
            pipeline_job_id='123456789',
            pipeline_task_id='987654321',
        )
        self.assertEqual(actual, expected)


class TestWorkspacePlaceholderResolution(unittest.TestCase):
    """Tests for workspace placeholder resolution."""

    def setUp(self):
        """Set up test environment."""
        # Initialize local config for testing
        from kfp import local

        local.init(runner=local.SubprocessRunner())
        # Workspace prefix respects TMPDIR (via tempfile.mkdtemp).
        self._workspace_prefix = os.path.join(
            tempfile.gettempdir(), 'kfp-workspace-'
        )

    def test_workspace_path_placeholder_resolution(self):
        """Test that workspace path placeholder is correctly resolved."""
        executor_input_dict = {
            'inputs': {
                'parameterValues': {'workspace_path': '{{$.workspace_path}}'}
            },
            'outputs': {'outputFile': '/tmp/outputs/output.txt'},
        }

        result = placeholder_utils.resolve_individual_placeholder(
            element='{{$.workspace_path}}',
            executor_input_dict=executor_input_dict,
            pipeline_resource_name='test-pipeline',
            task_resource_name='test-task',
            pipeline_root='/tmp/pipeline',
            pipeline_job_id='test-job-id',
            pipeline_task_id='test-task-id',
        )

        self.assertIsInstance(result, str)
        self.assertTrue(result.startswith(self._workspace_prefix))

    def test_embedded_workspace_placeholder(self):
        """Test embedded workspace placeholder resolution."""
        executor_input_dict = {
            'inputs': {
                'parameterValues': {
                    'file_path': os.path.join(
                        '{{$.workspace_path}}', 'data', 'file.txt'
                    )
                }
            },
            'outputs': {'outputFile': '/tmp/outputs/output.txt'},
        }

        result = placeholder_utils.resolve_individual_placeholder(
            element="os.path.join('{{$.workspace_path}}', 'data', 'file.txt')",
            executor_input_dict=executor_input_dict,
            pipeline_resource_name='test-pipeline',
            task_resource_name='test-task',
            pipeline_root='/tmp/pipeline',
            pipeline_job_id='test-job-id',
            pipeline_task_id='test-task-id',
        )

        self.assertIsInstance(result, str)
        self.assertIn('os.path.join', result)
        self.assertIn(self._workspace_prefix, result)
        self.assertIn('data', result)
        self.assertIn('file.txt', result)

    def test_workspace_configured_resolves(self):
        """Test that workspace placeholder resolves when workspace is
        configured."""
        executor_input_dict = {
            'inputs': {
                'parameterValues': {'workspace_path': '{{$.workspace_path}}'}
            },
            'outputs': {'outputFile': '/tmp/outputs/output.txt'},
        }

        result = placeholder_utils.resolve_individual_placeholder(
            element='{{$.workspace_path}}',
            executor_input_dict=executor_input_dict,
            pipeline_resource_name='test-pipeline',
            task_resource_name='test-task',
            pipeline_root='/tmp/pipeline',
            pipeline_job_id='test-job-id',
            pipeline_task_id='test-task-id',
        )

        # Should resolve to actual workspace path
        self.assertIsInstance(result, str)
        self.assertTrue(result.startswith(self._workspace_prefix))

    def test_literal_mount_path_replaced_for_subprocess(self):
        """'/kfp-workspace' should be replaced with host workspace in
        subprocess mode."""
        executor_input_dict = {
            'inputs': {'parameterValues': {}},
            'outputs': {'outputFile': '/tmp/outputs/output.txt'},
        }

        element = f'{dsl_constants.WORKSPACE_MOUNT_PATH}/data/file.txt'
        result = placeholder_utils.resolve_individual_placeholder(
            element=element,
            executor_input_dict=executor_input_dict,
            pipeline_resource_name='test-pipeline',
            task_resource_name='test-task',
            pipeline_root='/tmp/pipeline',
            pipeline_job_id='test-job-id',
            pipeline_task_id='test-task-id',
        )

        self.assertIsInstance(result, str)
        self.assertTrue(result.startswith(self._workspace_prefix))
        self.assertTrue(result.endswith('/data/file.txt'))

    def _resolve_parameter_values(self, parameter_values):
        executor_input_dict = {
            'inputs': {'parameterValues': parameter_values},
            'outputs': {'outputFile': '/tmp/outputs/output.txt'},
        }
        return placeholder_utils.resolve_self_references_in_executor_input(
            executor_input_dict=executor_input_dict,
            pipeline_resource_name='test-pipeline',
            task_resource_name='test-task',
            pipeline_root='/tmp/pipeline',
            pipeline_job_id='test-job-id',
            pipeline_task_id='test-task-id',
        )['inputs']['parameterValues']

    def _workspace_root(self):
        from kfp.local import config

        return config.LocalExecutionConfig.instance.workspace_root

    def test_workspace_placeholder_in_list_parameter(self):
        actual = self._resolve_parameter_values(
            {'paths': ['{{$.workspace_path}}/b', 'plain', 3, None]}
        )
        self.assertEqual(
            actual['paths'],
            [f'{self._workspace_root()}/b', 'plain', 3, None],
        )

    def test_workspace_placeholder_in_nested_dict_parameter(self):
        actual = self._resolve_parameter_values(
            {
                'config': {
                    'out': '{{$.workspace_path}}/out',
                    'inputs': [
                        '{{$.workspace_path}}/a',
                        {'deep': '{{$.workspace_path}}/c'},
                    ],
                    'count': 2,
                }
            }
        )
        root = self._workspace_root()
        self.assertEqual(
            actual['config'],
            {
                'out': f'{root}/out',
                'inputs': [f'{root}/a', {'deep': f'{root}/c'}],
                'count': 2,
            },
        )

    def test_workspace_placeholder_in_dict_key_is_not_substituted(self):
        # Matches the backend driver, which substitutes values only.
        actual = self._resolve_parameter_values(
            {'config': {'{{$.workspace_path}}': 'v'}}
        )
        self.assertEqual(actual['config'], {'{{$.workspace_path}}': 'v'})

    def test_literal_mount_path_in_list_parameter_is_not_substituted(self):
        # Matches the backend driver, which substitutes only the placeholder.
        literal = f'{dsl_constants.WORKSPACE_MOUNT_PATH}/data'
        actual = self._resolve_parameter_values(
            {'paths': [literal], 'config': {'out': literal}}
        )
        self.assertEqual(actual['paths'], [literal])
        self.assertEqual(actual['config'], {'out': literal})

    def test_placeholder_and_literal_mount_path_in_one_list_value(self):
        mixed = (
            '{{$.workspace_path}}/a '
            + dsl_constants.WORKSPACE_MOUNT_PATH
            + '/b'
        )
        actual = self._resolve_parameter_values({'args': [mixed]})
        self.assertEqual(
            actual['args'],
            [
                f'{self._workspace_root()}/a '
                f'{dsl_constants.WORKSPACE_MOUNT_PATH}/b'
            ],
        )

    def test_list_parameter_with_executor_input_placeholder(self):
        # {{$}} embeds the executor input, which must not contain an
        # unresolved workspace placeholder from a list parameter.
        executor_input_dict = {
            'inputs': {
                'parameterValues': {'paths': ['{{$.workspace_path}}/b']}
            },
            'outputs': {'outputFile': '/tmp/outputs/output.txt'},
        }
        command = placeholder_utils.replace_placeholders(
            full_command=['--executor_input', '{{$}}'],
            executor_input_dict=executor_input_dict,
            pipeline_resource_name='test-pipeline',
            task_resource_name='test-task',
            pipeline_root='/tmp/pipeline',
            unique_pipeline_id='test-job-id',
        )
        executor_input = json.loads(command[1])
        self.assertEqual(
            executor_input['inputs']['parameterValues']['paths'],
            [f'{self._workspace_root()}/b'],
        )


class TestWorkspacePlaceholderResolutionDocker(unittest.TestCase):
    """DockerRunner-specific workspace placeholder resolution."""

    def setUp(self):
        from kfp import local

        local.init(runner=local.DockerRunner())

    def test_workspace_placeholder_maps_to_mount_path(self):
        executor_input_dict = {
            'inputs': {'parameterValues': {}},
            'outputs': {'outputFile': '/tmp/outputs/output.txt'},
        }

        result = placeholder_utils.resolve_individual_placeholder(
            element='{{$.workspace_path}}/data/file.txt',
            executor_input_dict=executor_input_dict,
            pipeline_resource_name='test-pipeline',
            task_resource_name='test-task',
            pipeline_root='/tmp/pipeline',
            pipeline_job_id='test-job-id',
            pipeline_task_id='test-task-id',
        )

        self.assertEqual(
            result, f'{dsl_constants.WORKSPACE_MOUNT_PATH}/data/file.txt'
        )

    def test_literal_mount_path_kept_for_docker(self):
        executor_input_dict = {
            'inputs': {'parameterValues': {}},
            'outputs': {'outputFile': '/tmp/outputs/output.txt'},
        }

        element = f'{dsl_constants.WORKSPACE_MOUNT_PATH}/data/file.txt'
        result = placeholder_utils.resolve_individual_placeholder(
            element=element,
            executor_input_dict=executor_input_dict,
            pipeline_resource_name='test-pipeline',
            task_resource_name='test-task',
            pipeline_root='/tmp/pipeline',
            pipeline_job_id='test-job-id',
            pipeline_task_id='test-task-id',
        )

        self.assertEqual(result, element)

    def test_workspace_placeholder_in_list_maps_to_mount_path(self):
        executor_input_dict = {
            'inputs': {
                'parameterValues': {'paths': ['{{$.workspace_path}}/data']}
            },
            'outputs': {'outputFile': '/tmp/outputs/output.txt'},
        }
        actual = placeholder_utils.resolve_self_references_in_executor_input(
            executor_input_dict=executor_input_dict,
            pipeline_resource_name='test-pipeline',
            task_resource_name='test-task',
            pipeline_root='/tmp/pipeline',
            pipeline_job_id='test-job-id',
            pipeline_task_id='test-task-id',
        )
        self.assertEqual(
            actual['inputs']['parameterValues']['paths'],
            [f'{dsl_constants.WORKSPACE_MOUNT_PATH}/data'],
        )


class TestWorkspacePlaceholderMissing(unittest.TestCase):
    def test_raises_when_workspace_not_configured(self):
        # When placeholder or mount path appears and no workspace configured, raise
        from unittest import mock

        with mock.patch('kfp.local.config.LocalExecutionConfig.instance', None):
            with self.assertRaises(RuntimeError):
                placeholder_utils.resolve_individual_placeholder(
                    element='{{$.workspace_path}}/foo',
                    executor_input_dict={'outputs': {'outputFile': '/tmp/x'}},
                    pipeline_resource_name='p',
                    task_resource_name='t',
                    pipeline_root='/tmp/root',
                    pipeline_job_id='j',
                    pipeline_task_id='k',
                )

    def test_list_parameter_raises_when_workspace_not_configured(self):
        from unittest import mock

        with mock.patch('kfp.local.config.LocalExecutionConfig.instance', None):
            with self.assertRaises(RuntimeError):
                placeholder_utils.substitute_workspace_path_in_value(
                    ['{{$.workspace_path}}/foo']
                )

    def test_list_parameter_without_placeholder_needs_no_workspace(self):
        from unittest import mock

        with mock.patch('kfp.local.config.LocalExecutionConfig.instance', None):
            self.assertEqual(
                placeholder_utils.substitute_workspace_path_in_value(
                    ['a', {'b': 1}]
                ),
                ['a', {'b': 1}],
            )

    def test_literal_mount_path_in_list_needs_no_workspace(self):
        from unittest import mock

        literal = [f'{dsl_constants.WORKSPACE_MOUNT_PATH}/data']
        with mock.patch('kfp.local.config.LocalExecutionConfig.instance', None):
            self.assertEqual(
                placeholder_utils.substitute_workspace_path_in_value(literal),
                literal,
            )


if __name__ == '__main__':
    unittest.main()
