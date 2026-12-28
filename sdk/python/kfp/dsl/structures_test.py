# Copyright 2021-2022 The Kubeflow Authors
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
"""Tests for kfp.dsl.structures."""

import os
import tempfile
import textwrap
import unittest
from typing import Literal

from absl.testing import parameterized

from kfp import compiler, components, dsl
from kfp.dsl import component_factory, placeholders, structures
from kfp.pipeline_spec import pipeline_spec_pb2


class StructuresTest(parameterized.TestCase):
    def test_component_spec_with_placeholder_referencing_nonexisting_input_output(
        self,
    ):
        with self.assertRaisesRegex(
            ValueError,
            r'^Argument "InputValuePlaceholder" references nonexistent input: "input000".',
        ):
            structures.ComponentSpec(
                name='component_1',
                implementation=structures.Implementation(
                    container=structures.ContainerSpecImplementation(
                        image='alpine',
                        command=[
                            'sh',
                            '-c',
                            'set -ex\necho "$0" > "$1"',
                            placeholders.InputValuePlaceholder(
                                input_name='input000'
                            ),
                            placeholders.OutputPathPlaceholder(
                                output_name='output1'
                            ),
                        ],
                    )
                ),
                inputs={'input1': structures.InputSpec(type='String')},
                outputs={'output1': structures.OutputSpec(type='String')},
            )

        with self.assertRaisesRegex(
            ValueError,
            r'^Argument "OutputPathPlaceholder" references nonexistent output: "output000".',
        ):
            structures.ComponentSpec(
                name='component_1',
                implementation=structures.Implementation(
                    container=structures.ContainerSpecImplementation(
                        image='alpine',
                        command=[
                            'sh',
                            '-c',
                            'set -ex\necho "$0" > "$1"',
                            placeholders.InputValuePlaceholder(
                                input_name='input1'
                            ),
                            placeholders.OutputPathPlaceholder(
                                output_name='output000'
                            ),
                        ],
                    )
                ),
                inputs={'input1': structures.InputSpec(type='String')},
                outputs={'output1': structures.OutputSpec(type='String')},
            )

    def test_simple_component_spec_save_to_component_yaml(self):
        # tests writing old style (less verbose) and reading in new style (more verbose)
        original_component_spec = structures.ComponentSpec(
            name='component_1',
            implementation=structures.Implementation(
                container=structures.ContainerSpecImplementation(
                    image='alpine',
                    command=[
                        'sh',
                        '-c',
                        'set -ex\necho "$0" > "$1"',
                        "{{$.inputs.parameters['input1']}}",
                        "{{$.outputs.parameters['output1'].output_file}}",
                    ],
                )
            ),
            inputs={'input1': structures.InputSpec(type='String')},
            outputs={'output1': structures.OutputSpec(type='String')},
        )

        test_component = components.PythonComponent(
            # dummy python_func not used in behavior that is being tested
            python_func=lambda: None,
            component_spec=original_component_spec,
        )
        with tempfile.TemporaryDirectory() as tempdir:
            output_path = os.path.join(tempdir, 'component.yaml')
            compiler.Compiler().compile(test_component, output_path)

            # test that it can be read back correctly
            with open(output_path, 'r') as f:
                contents = f.read()
            new_component_spec = structures.ComponentSpec.from_yaml_documents(
                contents
            )

        self.assertEqual(original_component_spec, new_component_spec)

    def test_simple_component_spec_load_from_v2_component_yaml(self):
        component_yaml_v2 = textwrap.dedent("""\
components:
  comp-component-1:
    executorLabel: exec-component-1
    inputDefinitions:
      parameters:
        input1:
          parameterType: STRING
    outputDefinitions:
      parameters:
        output1:
          parameterType: STRING
deploymentSpec:
  executors:
    exec-component-1:
      container:
        command:
        - sh
        - -c
        - 'set -ex

          echo "$0" > "$1"'
        - '{{$.inputs.parameters[''input1'']}}'
        - '{{$.outputs.parameters[''output1''].output_file}}'
        image: alpine
pipelineInfo:
  name: component-1
root:
  dag:
    tasks:
      component-1:
        cachingOptions:
          enableCache: true
        componentRef:
          name: comp-component-1
        inputs:
          parameters:
            input1:
              componentInputParameter: input1
        taskInfo:
          name: component-1
  inputDefinitions:
    parameters:
      input1:
        parameterType: STRING
schemaVersion: 2.1.0
sdkVersion: kfp-2.0.0-alpha.2
        """)

        generated_spec = structures.ComponentSpec.from_yaml_documents(
            component_yaml_v2
        )

        expected_spec = structures.ComponentSpec(
            name='component-1',
            implementation=structures.Implementation(
                container=structures.ContainerSpecImplementation(
                    image='alpine',
                    command=[
                        'sh',
                        '-c',
                        'set -ex\necho "$0" > "$1"',
                        "{{$.inputs.parameters['input1']}}",
                        "{{$.outputs.parameters['output1'].output_file}}",
                    ],
                )
            ),
            inputs={'input1': structures.InputSpec(type='String')},
            outputs={'output1': structures.OutputSpec(type='String')},
        )

        self.assertEqual(generated_spec, expected_spec)


class TestContainerSpecImplementation(unittest.TestCase):
    def test_command_and_args(self):
        obj = structures.ContainerSpecImplementation(
            image='image', command=['command'], args=['args']
        )
        self.assertEqual(obj.command, ['command'])
        self.assertEqual(obj.args, ['args'])

        obj = structures.ContainerSpecImplementation(
            image='image', command=[], args=[]
        )
        self.assertEqual(obj.command, None)
        self.assertEqual(obj.args, None)

    def test_env(self):
        obj = structures.ContainerSpecImplementation(
            image='image',
            command=['command'],
            args=['args'],
            env={'env': 'env'},
        )
        self.assertEqual(obj.env, {'env': 'env'})

        obj = structures.ContainerSpecImplementation(
            image='image', command=[], args=[], env={}
        )
        self.assertEqual(obj.env, None)

    def test_from_container_dict_no_placeholders(self):
        expected_container_spec = structures.ContainerSpecImplementation(
            image='python:3.11',
            command=['sh', '-c', 'dummy'],
            args=['--executor_input', '{{$}}', '--function_to_execute', 'func'],
            env={'ENV1': 'val1'},
            resources=None,
        )

        container_dict = {
            'args': [
                '--executor_input',
                '{{$}}',
                '--function_to_execute',
                'func',
            ],
            'command': ['sh', '-c', 'dummy'],
            'image': 'python:3.11',
            'env': {'ENV1': 'val1'},
        }

        loaded_container_spec = (
            structures.ContainerSpecImplementation.from_container_dict(
                container_dict
            )
        )
        self.assertEqual(expected_container_spec, loaded_container_spec)

    def test_raise_error_if_access_artifact_by_itself(self):

        def comp_with_artifact_input(dataset: dsl.Input[dsl.Dataset]):
            return dsl.ContainerSpec(
                image='gcr.io/my-image',
                command=['sh', 'run.sh'],
                args=[dataset],
            )

        def comp_with_artifact_output(
            dataset_old: dsl.Output[dsl.Dataset],
            dataset_new: dsl.Output[dsl.Dataset],
            optional_input: str = 'default',
        ):
            return dsl.ContainerSpec(
                image='gcr.io/my-image',
                command=['sh', 'run.sh'],
                args=[
                    dsl.IfPresentPlaceholder(
                        input_name='optional_input',
                        then=[dataset_old],
                        else_=[dataset_new],
                    )
                ],
            )

        self.assertRaisesRegex(
            ValueError,
            r'Cannot access artifact by itself in the container definition.',
            component_factory.create_container_component_from_func,
            comp_with_artifact_input,
        )
        self.assertRaisesRegex(
            ValueError,
            r'Cannot access artifact by itself in the container definition.',
            component_factory.create_container_component_from_func,
            comp_with_artifact_output,
        )


class TestComponentSpec(unittest.TestCase):
    def test_inputs(self):
        obj = structures.ComponentSpec(
            name='name',
            implementation=structures.Implementation(container=None),
            inputs={},
        )
        self.assertEqual(obj.inputs, None)

    def test_outputs(self):
        obj = structures.ComponentSpec(
            name='name',
            implementation=structures.Implementation(container=None),
            outputs={},
        )
        self.assertEqual(obj.outputs, None)


class TestInputSpec(unittest.TestCase):
    def test_equality(self):
        self.assertEqual(
            structures.InputSpec(type='String', default=None),
            structures.InputSpec(type='String', default=None),
        )
        self.assertNotEqual(
            structures.InputSpec(type='String', default=None),
            structures.InputSpec(type='String', default='test', optional=True),
        )
        self.assertEqual(
            structures.InputSpec(type='List', default=None),
            structures.InputSpec(type='typing.List', default=None),
        )
        self.assertEqual(
            structures.InputSpec(type='List', default=None),
            structures.InputSpec(type='typing.List[int]', default=None),
        )
        self.assertEqual(
            structures.InputSpec(type='List'),
            structures.InputSpec(type='typing.List[typing.Dict[str, str]]'),
        )

    def test_optional(self):
        input_spec = structures.InputSpec(
            type='String', default=None, optional=True
        )
        self.assertEqual(input_spec.default, None)
        self.assertEqual(input_spec.optional, True)

        input_spec = structures.InputSpec(type='String')
        self.assertEqual(input_spec.default, None)
        self.assertEqual(input_spec.optional, False)

    def test_from_ir_component_inputs_dict(self):
        parameter_dict = {'parameterType': 'STRING'}
        input_spec = structures.InputSpec.from_ir_component_inputs_dict(
            parameter_dict
        )
        self.assertEqual(input_spec.type, 'String')
        self.assertEqual(input_spec.default, None)

        parameter_dict = {'parameterType': 'NUMBER_INTEGER'}
        input_spec = structures.InputSpec.from_ir_component_inputs_dict(
            parameter_dict
        )
        self.assertEqual(input_spec.type, 'Integer')
        self.assertEqual(input_spec.default, None)

        parameter_dict = {
            'defaultValue': 'default value',
            'parameterType': 'STRING',
        }
        input_spec = structures.InputSpec.from_ir_component_inputs_dict(
            parameter_dict
        )
        self.assertEqual(input_spec.type, 'String')
        self.assertEqual(input_spec.default, 'default value')

        input_spec = structures.InputSpec.from_ir_component_inputs_dict(
            parameter_dict
        )
        self.assertEqual(input_spec.type, 'String')
        self.assertEqual(input_spec.default, 'default value')

        artifact_dict = {
            'artifactType': {
                'schemaTitle': 'system.Artifact',
                'schemaVersion': '0.0.1',
            }
        }
        input_spec = structures.InputSpec.from_ir_component_inputs_dict(
            artifact_dict
        )
        self.assertEqual(input_spec.type, 'system.Artifact@0.0.1')

    def test_assert_optional_must_be_true_when_default_is_not_none(self):
        with self.assertRaisesRegex(
            ValueError, r'must be True if `default` is not None'
        ):
            input_spec = structures.InputSpec(type='String', default='text')

    def test_default_matching_literals_is_valid(self):
        input_spec = structures.InputSpec(
            type='String', default='a', optional=True, literals=['a', 'b']
        )
        self.assertEqual(input_spec.default, 'a')

    def test_default_not_in_literals_raises(self):
        with self.assertRaisesRegex(
            ValueError,
            r"Default value 'z' is not one of the allowed values \['a', 'b'\]",
        ):
            structures.InputSpec(
                type='String', default='z', optional=True, literals=['a', 'b']
            )

    def test_no_default_with_literals_is_valid(self):
        input_spec = structures.InputSpec(
            type='String', optional=False, literals=['a', 'b']
        )
        self.assertIsNone(input_spec.default)


class TestOutputSpec(parameterized.TestCase):
    def test_from_ir_component_outputs_dict(self):
        parameter_dict = {'parameterType': 'STRING'}
        output_spec = structures.OutputSpec.from_ir_component_outputs_dict(
            parameter_dict
        )
        self.assertEqual(output_spec.type, 'String')

        artifact_dict = {
            'artifactType': {
                'schemaTitle': 'system.Artifact',
                'schemaVersion': '0.0.1',
            }
        }
        output_spec = structures.OutputSpec.from_ir_component_outputs_dict(
            artifact_dict
        )
        self.assertEqual(output_spec.type, 'system.Artifact@0.0.1')


class TestReadInComponent(parameterized.TestCase):
    def test_simple_placeholder(self):
        compiled_yaml = textwrap.dedent("""
components:
  comp-component1:
    executorLabel: exec-component1
    inputDefinitions:
      parameters:
        input1:
          parameterType: STRING
    outputDefinitions:
      artifacts:
        output1:
          artifactType:
            schemaTitle: system.Artifact
            schemaVersion: 0.0.1
deploymentSpec:
  executors:
    exec-component1:
      container:
        args:
        - '{{$.inputs.parameters[''input1'']}}'
        - '{{$.outputs.artifacts[''output1''].path}}'
        command:
        - sh
        - -c
        - echo "$0" >> "$1"
        image: alpine
pipelineInfo:
  name: component1
root:
  dag:
    tasks:
      component1:
        cachingOptions:
          enableCache: true
        componentRef:
          name: comp-component1
        inputs:
          parameters:
            input1:
              componentInputParameter: input1
        taskInfo:
          name: component1
  inputDefinitions:
    parameters:
      input1:
        parameterType: STRING
schemaVersion: 2.1.0
sdkVersion: kfp-2.0.0-alpha.2""")
        loaded_component_spec = structures.ComponentSpec.from_yaml_documents(
            compiled_yaml
        )
        component_spec = structures.ComponentSpec(
            name='component1',
            implementation=structures.Implementation(
                container=structures.ContainerSpecImplementation(
                    image='alpine',
                    command=['sh', '-c', 'echo "$0" >> "$1"'],
                    args=[
                        "{{$.inputs.parameters['input1']}}",
                        "{{$.outputs.artifacts['output1'].path}}",
                    ],
                    env=None,
                    resources=None,
                ),
                graph=None,
                importer=None,
            ),
            description=None,
            inputs={
                'input1': structures.InputSpec(type='String', default=None)
            },
            outputs={
                'output1': structures.OutputSpec(type='system.Artifact@0.0.1')
            },
        )
        self.assertEqual(loaded_component_spec, component_spec)

    def test_if_placeholder(self):
        compiled_yaml = textwrap.dedent("""
components:
  comp-if:
    executorLabel: exec-if
    inputDefinitions:
      parameters:
        optional_input_1:
          parameterType: STRING
deploymentSpec:
  executors:
    exec-if:
      container:
        args:
        - 'input: '
        - '{{$.inputs.parameters[''optional_input_1'']}}'
        command:
        - sh
        - -c
        - echo "$0" "$1"
        image: alpine
pipelineInfo:
  name: if
root:
  dag:
    tasks:
      if:
        cachingOptions:
          enableCache: true
        componentRef:
          name: comp-if
        inputs:
          parameters:
            optional_input_1:
              componentInputParameter: optional_input_1
        taskInfo:
          name: if
  inputDefinitions:
    parameters:
      optional_input_1:
        parameterType: STRING
schemaVersion: 2.1.0
sdkVersion: kfp-2.0.0-alpha.2""")
        loaded_component_spec = structures.ComponentSpec.from_yaml_documents(
            compiled_yaml
        )
        component_spec = structures.ComponentSpec(
            name='if',
            implementation=structures.Implementation(
                container=structures.ContainerSpecImplementation(
                    image='alpine',
                    command=['sh', '-c', 'echo "$0" "$1"'],
                    args=[
                        'input: ',
                        "{{$.inputs.parameters['optional_input_1']}}",
                    ],
                    env=None,
                    resources=None,
                ),
                graph=None,
                importer=None,
            ),
            description=None,
            inputs={
                'optional_input_1': structures.InputSpec(
                    type='String', default=None
                )
            },
            outputs=None,
        )
        self.assertEqual(loaded_component_spec, component_spec)

    def test_concat_placeholder(self):
        compiled_yaml = textwrap.dedent("""
components:
  comp-concat:
    executorLabel: exec-concat
    inputDefinitions:
      parameters:
        input1:
          parameterType: STRING
        input2:
          parameterType: STRING
deploymentSpec:
  executors:
    exec-concat:
      container:
        command:
        - sh
        - -c
        - echo "$0"
        - '{{$.inputs.parameters[''input1'']}}+{{$.inputs.parameters[''input2'']}}'
        image: alpine
pipelineInfo:
  name: concat
root:
  dag:
    tasks:
      concat:
        cachingOptions:
          enableCache: true
        componentRef:
          name: comp-concat
        inputs:
          parameters:
            input1:
              componentInputParameter: input1
            input2:
              componentInputParameter: input2
        taskInfo:
          name: concat
  inputDefinitions:
    parameters:
      input1:
        parameterType: STRING
      input2:
        parameterType: STRING
schemaVersion: 2.1.0
sdkVersion: kfp-2.0.0-alpha.2""")
        loaded_component_spec = structures.ComponentSpec.from_yaml_documents(
            compiled_yaml
        )
        component_spec = structures.ComponentSpec(
            name='concat',
            implementation=structures.Implementation(
                container=structures.ContainerSpecImplementation(
                    image='alpine',
                    command=[
                        'sh',
                        '-c',
                        'echo "$0"',
                        "{{$.inputs.parameters['input1']}}+{{$.inputs.parameters['input2']}}",
                    ],
                    args=None,
                    env=None,
                    resources=None,
                ),
                graph=None,
                importer=None,
            ),
            description=None,
            inputs={
                'input1': structures.InputSpec(type='String', default=None),
                'input2': structures.InputSpec(type='String', default=None),
            },
            outputs=None,
        )
        self.assertEqual(loaded_component_spec, component_spec)

    def test_description_extraction_index_out_of_bounds(self):
        compiled_yaml = textwrap.dedent("""\
            {pipelineInfo: {name: component-1}, components: {}, root: {dag: {tasks: {}}}, deploymentSpec: {executors: {}}}
            # some comment
            # Description: some text
            #              continued text""")
        loaded_component_spec = structures.ComponentSpec.from_yaml_documents(
            compiled_yaml
        )
        self.assertEqual(
            loaded_component_spec.description, 'some text\ncontinued text'
        )


class TestNormalizeTimeString(parameterized.TestCase):
    @parameterized.parameters(
        [
            ('1 hour', '1h'),
            ('2 hours', '2h'),
            ('2hours', '2h'),
            ('2 w', '2w'),
            ('2d', '2d'),
            ('0.5 hours', '0.5h'),
            ('1.5m', '1.5m'),
            ('0.25h', '0.25h'),
        ]
    )
    def test(self, unnorm: str, norm: str):
        self.assertEqual(structures.normalize_time_string(unnorm), norm)

    def test_multipart_duration_raises(self):
        with self.assertRaisesRegex(ValueError, 'Invalid duration string:'):
            structures.convert_duration_to_seconds('1 day 1 hour')

    def test_non_int_value_raises(self):
        with self.assertRaisesRegex(ValueError, 'Invalid duration string:'):
            structures.convert_duration_to_seconds('one hour')

    @parameterized.parameters(['.5h', '1.h', '1.2.3h'])
    def test_malformed_decimal_raises(self, duration: str):
        with self.assertRaisesRegex(ValueError, 'Invalid duration string:'):
            structures.normalize_time_string(duration)


class TestConvertDurationToSeconds(parameterized.TestCase):
    @parameterized.parameters(
        [
            ('1 hour', 3600),
            ('2 hours', 7200),
            ('2hours', 7200),
            ('2 w', 1209600),
            ('2d', 172800),
            ('0.5h', 1800),
            ('1.5m', 90),
            ('0.25h', 900),
            ('2.5m', 150),
            ('2.05m', 123),
        ]
    )
    def test(self, duration: str, seconds: int):
        self.assertEqual(
            structures.convert_duration_to_seconds(duration), seconds
        )

    def test_unsupported_duration_unit(self):
        with self.assertRaisesRegex(ValueError, 'Unsupported duration unit:'):
            structures.convert_duration_to_seconds('1 year')

    @parameterized.parameters(['0.5s', '2.5s', '1.5s'])
    def test_non_whole_second_result_raises(self, duration: str):
        with self.assertRaisesRegex(
            ValueError, 'must resolve to a whole number of seconds'
        ):
            structures.convert_duration_to_seconds(duration)


class TestRetryPolicy(unittest.TestCase):
    def test_to_proto(self):
        retry_policy_struct = structures.RetryPolicy(
            max_retry_count=10,
            backoff_duration='1h',
            backoff_factor=1.5,
            backoff_max_duration='2 weeks',
        )

        retry_policy_proto = retry_policy_struct.to_proto()
        self.assertEqual(retry_policy_proto.max_retry_count, 10)
        self.assertEqual(retry_policy_proto.backoff_duration.seconds, 3600)
        self.assertEqual(retry_policy_proto.backoff_factor, 1.5)
        self.assertEqual(
            retry_policy_proto.backoff_max_duration.seconds, 1209600
        )

    def test_to_proto_with_policy(self):
        _Policy = pipeline_spec_pb2.PipelineTaskSpec.RetryPolicy.Policy
        retry_policy_struct = structures.RetryPolicy(
            max_retry_count=2, policy='OnError'
        )
        retry_policy_proto = retry_policy_struct.to_proto()
        self.assertEqual(retry_policy_proto.max_retry_count, 2)
        self.assertEqual(retry_policy_proto.policy, _Policy.POLICY_ON_ERROR)

    def test_to_proto_policy_unspecified_by_default(self):
        _Policy = pipeline_spec_pb2.PipelineTaskSpec.RetryPolicy.Policy
        retry_policy_struct = structures.RetryPolicy(max_retry_count=1)
        retry_policy_proto = retry_policy_struct.to_proto()
        self.assertEqual(retry_policy_proto.policy, _Policy.POLICY_UNSPECIFIED)

    def test_to_proto_all_policy_values(self):
        _Policy = pipeline_spec_pb2.PipelineTaskSpec.RetryPolicy.Policy
        expected = {
            'Always': _Policy.POLICY_ALWAYS,
            'OnFailure': _Policy.POLICY_ON_FAILURE,
            'OnError': _Policy.POLICY_ON_ERROR,
            'OnTransientError': _Policy.POLICY_ON_TRANSIENT_ERROR,
        }
        for policy_str, proto_val in expected.items():
            with self.subTest(policy=policy_str):
                proto = structures.RetryPolicy(
                    max_retry_count=1, policy=policy_str
                ).to_proto()
                self.assertEqual(proto.policy, proto_val)


class TestLoadDocumentsFromYAML(unittest.TestCase):
    def test_no_documents(self):
        with self.assertRaisesRegex(
            ValueError,
            r'Expected one or two YAML documents in the IR YAML file\. Got\: 0\.',
        ):
            structures.load_documents_from_yaml('')

    def test_one_document(self):
        doc1, doc2 = structures.load_documents_from_yaml(
            textwrap.dedent("""\
            key1: value1
            """)
        )
        self.assertEqual(doc1, {'key1': 'value1'})
        self.assertEqual(doc2, {})

    def test_two_documents(self):
        doc1, doc2 = structures.load_documents_from_yaml(
            textwrap.dedent("""\
            key1: value1
            ---
            key2: value2
            """)
        )
        self.assertEqual(doc1, {'key1': 'value1'})
        self.assertEqual(doc2, {'key2': 'value2'})

    def test_three_documents(self):
        with self.assertRaisesRegex(
            ValueError,
            r'Expected one or two YAML documents in the IR YAML file\. Got\: 3\.',
        ):
            structures.load_documents_from_yaml(
                textwrap.dedent("""\
                key3: value3
                ---
                key3: value3
                ---
                key3: value3
                """)
            )


class TestInputSpecLiteralsDeserialization(unittest.TestCase):
    """Regression tests for P2: InputSpec.from_ir_component_inputs_dict()
    reading literals."""

    def test_literals_preserved_in_yaml_roundtrip(self):
        """Literals should be preserved through
        save_to_component_yaml/load_component_from_file."""

        @dsl.component
        def comp_with_literal(choice: Literal['a', 'b', 'c'] = 'a') -> str:
            return choice

        # Save component to YAML
        with tempfile.NamedTemporaryFile(
            mode='w', suffix='.yaml', delete=False
        ) as f:
            yaml_path = f.name
        try:
            compiler.Compiler().compile(
                pipeline_func=comp_with_literal, package_path=yaml_path
            )

            # Load component from YAML
            loaded_comp = components.load_component_from_file(yaml_path)

            # Verify literals are preserved
            self.assertEqual(
                ['a', 'b', 'c'],
                loaded_comp.component_spec.inputs['choice'].literals,
            )
            self.assertEqual(
                'String', loaded_comp.component_spec.inputs['choice'].type
            )
        finally:
            os.unlink(yaml_path)

    def test_from_ir_component_inputs_dict_reads_string_literals(self):
        """InputSpec.from_ir_component_inputs_dict should read string literals
        from IR."""
        ir_dict = {
            'parameterType': 'STRING',
            'defaultValue': {'stringValue': 'a'},
            'isOptional': True,
            'literals': [
                {'stringValue': 'a'},
                {'stringValue': 'b'},
                {'stringValue': 'c'},
            ],
        }

        input_spec = structures.InputSpec.from_ir_component_inputs_dict(ir_dict)

        self.assertEqual('String', input_spec.type)
        self.assertEqual('a', input_spec.default)
        self.assertTrue(input_spec.optional)
        self.assertEqual(['a', 'b', 'c'], input_spec.literals)

    def test_from_ir_component_inputs_dict_reads_integer_literals(self):
        """InputSpec.from_ir_component_inputs_dict should read integer literals
        from IR."""
        ir_dict = {
            'parameterType': 'NUMBER_INTEGER',
            'defaultValue': {'numberValue': 1.0},  # Proto stores as float
            'isOptional': True,
            'literals': [
                {'numberValue': 1.0},
                {'numberValue': 2.0},
                {'numberValue': 3.0},
            ],
        }

        input_spec = structures.InputSpec.from_ir_component_inputs_dict(ir_dict)

        self.assertEqual('Integer', input_spec.type)
        self.assertEqual(
            1.0, input_spec.default
        )  # Default stays as proto provided it
        self.assertTrue(input_spec.optional)
        self.assertEqual(
            [1, 2, 3], input_spec.literals
        )  # Literals cast back to int

    def test_from_ir_component_inputs_dict_reads_float_literals(self):
        """InputSpec.from_ir_component_inputs_dict should read float literals
        from IR."""
        ir_dict = {
            'parameterType': 'NUMBER_DOUBLE',
            'defaultValue': {'numberValue': 1.5},
            'isOptional': True,
            'literals': [
                {'numberValue': 1.5},
                {'numberValue': 2.5},
            ],
        }

        input_spec = structures.InputSpec.from_ir_component_inputs_dict(ir_dict)

        self.assertEqual('Float', input_spec.type)
        self.assertEqual(1.5, input_spec.default)
        self.assertTrue(input_spec.optional)
        self.assertEqual([1.5, 2.5], input_spec.literals)

    def test_bool_default_for_numeric_literal_raises(self):
        # True == 1 and False == 0 in Python, so a bool must be rejected
        # before the membership check.
        for default in (True, False):
            with self.subTest(default=default):
                with self.assertRaisesRegex(
                    ValueError, 'is not one of the allowed values'
                ):
                    structures.InputSpec(
                        type='Integer',
                        default=default,
                        optional=True,
                        literals=[0, 1],
                    )

    def test_from_ir_integer_literal_with_float_default_is_valid(self):
        # Proto stores numbers as doubles, so YAML holds the default 1 as 1.0.
        input_spec = structures.InputSpec.from_ir_component_inputs_dict(
            {
                'parameterType': 'NUMBER_INTEGER',
                'defaultValue': 1.0,
                'isOptional': True,
                'literals': [0.0, 1.0],
            }
        )

        self.assertEqual(1.0, input_spec.default)
        self.assertEqual([0, 1], input_spec.literals)

    def test_from_ir_component_inputs_dict_reads_empty_string_literal(self):
        ir_dict = {
            'parameterType': 'STRING',
            'defaultValue': {'stringValue': ''},
            'isOptional': True,
            'literals': [{'stringValue': ''}, {'stringValue': 'a'}],
        }

        input_spec = structures.InputSpec.from_ir_component_inputs_dict(ir_dict)

        self.assertEqual('', input_spec.default)
        self.assertEqual(['', 'a'], input_spec.literals)

    def test_from_ir_component_inputs_dict_keeps_struct_default(self):
        for default in (
            {'stringValue': 'keep', 'other': 1},
            {'stringValue': 'keep'},
        ):
            with self.subTest(default=default):
                input_spec = structures.InputSpec.from_ir_component_inputs_dict(
                    {
                        'parameterType': 'STRUCT',
                        'defaultValue': default,
                        'isOptional': True,
                    }
                )
                self.assertEqual(default, input_spec.default)

    def test_from_ir_component_inputs_dict_no_literals_field(self):
        """InputSpec.from_ir_component_inputs_dict should handle missing
        literals field gracefully."""
        ir_dict = {
            'parameterType': 'STRING',
            'defaultValue': {'stringValue': 'default'},
            'isOptional': True,
        }

        input_spec = structures.InputSpec.from_ir_component_inputs_dict(ir_dict)

        self.assertEqual('String', input_spec.type)
        self.assertEqual('default', input_spec.default)
        self.assertTrue(input_spec.optional)
        self.assertIsNone(input_spec.literals)

class LoadSameNamePipelineTest(parameterized.TestCase):

    def test_load_pipeline_sharing_name_with_component(self) -> None:
        @dsl.component
        def preprocess(text: str) -> str:
            return text.strip()

        @dsl.component
        def train(data: str, epochs: int) -> str:
            return f'model({data}, {epochs})'

        @dsl.pipeline(name='train')
        def train_pipeline(text: str, epochs: int = 3) -> str:
            cleaned = preprocess(text=text)
            return train(data=cleaned.output, epochs=epochs).output

        with tempfile.TemporaryDirectory() as tmpdir:
            yaml_path = os.path.join(tmpdir, 'train.yaml')
            compiler.Compiler().compile(train_pipeline, yaml_path)
            loaded = components.load_component_from_file(yaml_path)

        self.assertEqual(
            sorted(loaded.component_spec.inputs), ['epochs', 'text']
        )
        self.assertEqual(sorted(loaded.component_spec.outputs), ['Output'])
        self.assertIsNotNone(loaded.component_spec.implementation.graph)
        self.assertIsNone(loaded.component_spec.implementation.container)
        tasks = loaded.component_spec.implementation.graph.root.dag.tasks
        self.assertEqual(len(tasks), 2)
        self.assertEqual(
            sorted(t.component_ref.name for t in tasks.values()),
            ['comp-preprocess', 'comp-train'],
        )

    def test_load_nested_pipeline_sharing_name_with_subpipeline(self) -> None:
        @dsl.component
        def step(val: str) -> str:
            return val

        @dsl.pipeline(name='etl')
        def sub_etl(x: str) -> str:
            return step(val=x).output

        @dsl.pipeline(name='etl')
        def outer_etl(source: str, extra: str = 'ok') -> str:
            return sub_etl(x=source).output

        with tempfile.TemporaryDirectory() as tmpdir:
            yaml_path = os.path.join(tmpdir, 'etl.yaml')
            compiler.Compiler().compile(outer_etl, yaml_path)
            loaded = components.load_component_from_file(yaml_path)

        self.assertEqual(
            sorted(loaded.component_spec.inputs), ['extra', 'source']
        )
        self.assertEqual(sorted(loaded.component_spec.outputs), ['Output'])
        self.assertIsNotNone(loaded.component_spec.implementation.graph)
        self.assertIsNone(loaded.component_spec.implementation.container)
        tasks = loaded.component_spec.implementation.graph.root.dag.tasks
        self.assertEqual(len(tasks), 1)
        self.assertEqual(
            next(iter(tasks.values())).component_ref.name, 'comp-etl'
        )

    def test_load_single_task_pipeline_sharing_name_with_different_inputs(
        self,
    ) -> None:
        @dsl.component
        def train(data: str, epochs: int) -> str:
            return f'model({data}, {epochs})'

        @dsl.pipeline(name='train')
        def wrapper_pipeline(raw_text: str) -> str:
            return train(data=raw_text, epochs=5).output

        with tempfile.TemporaryDirectory() as tmpdir:
            yaml_path = os.path.join(tmpdir, 'wrapper.yaml')
            compiler.Compiler().compile(wrapper_pipeline, yaml_path)
            loaded = components.load_component_from_file(yaml_path)

        self.assertEqual(sorted(loaded.component_spec.inputs), ['raw_text'])
        self.assertEqual(sorted(loaded.component_spec.outputs), ['Output'])
        self.assertIsNotNone(loaded.component_spec.implementation.graph)
        self.assertIsNone(loaded.component_spec.implementation.container)

    def test_load_single_task_pipeline_with_no_outputs(self) -> None:
        @dsl.component
        def train(data: str) -> str:
            return data

        @dsl.pipeline(name='train')
        def no_output_pipeline(data: str) -> None:
            train(data=data)

        with tempfile.TemporaryDirectory() as tmpdir:
            yaml_path = os.path.join(tmpdir, 'no_out.yaml')
            compiler.Compiler().compile(no_output_pipeline, yaml_path)
            loaded = components.load_component_from_file(yaml_path)

        self.assertEqual(sorted(loaded.component_spec.inputs), ['data'])
        self.assertFalse(loaded.component_spec.outputs)
        self.assertIsNotNone(loaded.component_spec.implementation.graph)
        self.assertIsNone(loaded.component_spec.implementation.container)

    def test_load_single_task_pipeline_with_swapped_inputs_and_task_settings(
        self,
    ) -> None:
        @dsl.component
        def train(first: str, second: str) -> str:
            return f'{first}:{second}'

        @dsl.pipeline(name='train')
        def swapped_pipeline(first: str, second: str) -> str:
            task = train(first=second, second=first)
            task.set_caching_options(False)
            return task.output

        with tempfile.TemporaryDirectory() as tmpdir:
            yaml_path = os.path.join(tmpdir, 'swapped.yaml')
            compiler.Compiler().compile(swapped_pipeline, yaml_path)
            loaded = components.load_component_from_file(yaml_path)

        self.assertEqual(
            sorted(loaded.component_spec.inputs), ['first', 'second']
        )
        self.assertIsNotNone(loaded.component_spec.implementation.graph)
        self.assertIsNone(loaded.component_spec.implementation.container)

    def test_load_compiled_single_component_with_overridden_default_remains_container(
        self,
    ) -> None:
        @dsl.component
        def train(data: str, epochs: int = 3) -> str:
            return f'model({data}, {epochs})'

        with tempfile.TemporaryDirectory() as tmpdir:
            yaml_path = os.path.join(tmpdir, 'single_comp_override.yaml')
            compiler.Compiler().compile(
                train, yaml_path, pipeline_parameters={'epochs': 10}
            )
            loaded = components.load_component_from_file(yaml_path)

        self.assertEqual(
            sorted(loaded.component_spec.inputs), ['data', 'epochs']
        )
        self.assertIsNotNone(loaded.component_spec.implementation.container)
        self.assertIsNone(loaded.component_spec.implementation.graph)

        @dsl.pipeline(name='parent')
        def parent_pipeline() -> str:
            task = loaded(data='sample')
            task.set_env_variable('TEST_VAR', '1')
            return task.output

        self.assertIsNotNone(parent_pipeline.component_spec)


if __name__ == '__main__':
    unittest.main()
