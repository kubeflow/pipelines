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
"""Tests for kfp.dsl.pipeline_task."""

import textwrap
import unittest

from absl.testing import parameterized

from kfp import dsl
from kfp.dsl import pipeline_channel, pipeline_task, placeholders, structures

V2_YAML = textwrap.dedent("""\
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
sdkVersion: kfp-2.0.0-alpha.2
""")


class PipelineTaskTest(parameterized.TestCase):
    def test_create_pipeline_task_valid(self):
        expected_component_spec = structures.ComponentSpec(
            name='component1',
            implementation=structures.Implementation(
                container=structures.ContainerSpecImplementation(
                    image='alpine',
                    command=['sh', '-c', 'echo "$0" >> "$1"'],
                    args=[
                        placeholders.InputValuePlaceholder(
                            input_name='input1'
                        )._to_string(),
                        placeholders.OutputPathPlaceholder(
                            output_name='output1'
                        )._to_string(),
                    ],
                )
            ),
            inputs={
                'input1': structures.InputSpec(type='String'),
            },
            outputs={
                'output1': structures.OutputSpec(type='system.Artifact@0.0.1'),
            },
        )
        expected_task_spec = structures.TaskSpec(
            name='component1',
            inputs={'input1': 'value'},
            dependent_tasks=[],
            component_ref='component1',
        )
        expected_container_spec = structures.ContainerSpecImplementation(
            image='alpine',
            command=['sh', '-c', 'echo "$0" >> "$1"'],
            args=[
                "{{$.inputs.parameters['input1']}}",
                "{{$.outputs.artifacts['output1'].path}}",
            ],
        )

        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )
        self.assertEqual(task._task_spec, expected_task_spec)
        self.assertEqual(task.component_spec, expected_component_spec)
        self.assertEqual(task.container_spec, expected_container_spec)

    def test_create_pipeline_task_invalid_wrong_input(self):
        with self.assertRaisesRegex(
            ValueError,
            "Component 'component1' got an unexpected input: 'input0'.",
        ):
            task = pipeline_task.PipelineTask(
                component_spec=structures.ComponentSpec.from_yaml_documents(
                    V2_YAML
                ),
                args={
                    'input1': 'value',
                    'input0': 'abc',
                },
            )

    def test_set_caching_options(self):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )
        task.set_caching_options(False)
        self.assertEqual(False, task._task_spec.enable_caching)

    def test_register_pipeline_channels_deduplicates_channels(self):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )
        channel = pipeline_channel.PipelineParameterChannel(
            name='secret_name',
            channel_type='String',
        )

        task.register_pipeline_channels([channel, channel])

        self.assertEqual(task.channel_inputs, [channel])

    @parameterized.parameters(
        {
            'cpu': '123',
            'expected_cpu': '123',
        },
        {
            'cpu': '123m',
            'expected_cpu': '123m',
        },
        {
            'cpu': '123.0',
            'expected_cpu': '123.0',
        },
        {
            'cpu': '123.0m',
            'expected_cpu': '123.0m',
        },
    )
    def test_set_valid_cpu_request_limit(self, cpu: str, expected_cpu: str):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )
        task.set_cpu_request(cpu)
        self.assertEqual(
            expected_cpu, task.container_spec.resources.cpu_request
        )
        task.set_cpu_limit(cpu)
        self.assertEqual(expected_cpu, task.container_spec.resources.cpu_limit)

    @parameterized.parameters(
        {
            'gpu_limit': '1',
            'expected_gpu_number': '1',
        },
    )
    def test_set_valid_gpu_limit(
        self, gpu_limit: str, expected_gpu_number: str
    ):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )
        with self.assertWarnsRegex(
            DeprecationWarning,
            "'set_gpu_limit' is deprecated. Please use 'set_accelerator_limit' instead.",
        ):
            task.set_gpu_limit(gpu_limit)
        self.assertEqual(
            expected_gpu_number, task.container_spec.resources.accelerator_count
        )

    def test_add_valid_node_selector_constraint(self):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )
        with self.assertWarnsRegex(
            DeprecationWarning,
            "'add_node_selector_constraint' is deprecated. Please use 'set_accelerator_type' instead.",
        ):
            task.add_node_selector_constraint('TPU_V3')
        self.assertEqual(
            task.container_spec.resources.accelerator_type, 'TPU_V3'
        )

    @parameterized.parameters(
        {
            'limit': '1',
            'expected_limit': '1',
        },
        {
            'limit': 1,
            'expected_limit': '1',
        },
        {
            'limit': 16,
            'expected_limit': '16',
        },
        # Values that were previously rejected by the hardcoded allowlist
        # but are valid Kubernetes accelerator counts.
        {
            'limit': 3,
            'expected_limit': '3',
        },
        {
            'limit': 32,
            'expected_limit': '32',
        },
        {
            'limit': 128,
            'expected_limit': '128',
        },
        # Zero is a valid boundary value.
        {
            'limit': 0,
            'expected_limit': '0',
        },
    )
    def test_set_accelerator_limit(self, limit, expected_limit):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )

        task.set_accelerator_limit(limit)
        self.assertEqual(
            expected_limit, task.container_spec.resources.accelerator_count
        )

    @parameterized.parameters(
        {'limit': -1},
        {'limit': -128},
        {'limit': 'abc'},
        {'limit': '1.5'},
        {'limit': '-1'},
        # Numeric floats must be rejected at call time, not at compile time.
        {'limit': 1.5},
        {'limit': 2.0},
        {'limit': -1.5},
        # bool is a subclass of int; guard against it being accepted.
        {'limit': True},
        {'limit': False},
        {'limit': None},
        {'limit': ['1']},
        {'limit': {'count': 1}},
        {'limit': '2\n'},
        # Only ASCII digits are accepted.
        {'limit': '\u0662'},  # Arabic-Indic digit two
        {'limit': '\u0968'},  # Devanagari digit two
        {'limit': '\uff12'},  # Fullwidth digit two
        {'limit': '1\u0662'},  # ASCII and non-ASCII digits mixed
    )
    def test_set_accelerator_limit_invalid(self, limit):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )
        with self.assertRaisesRegex(
            ValueError, 'limit must be a non-negative integer.'
        ):
            task.set_accelerator_limit(limit)

    def test_set_gpu_limit_rejects_non_ascii_digits(self):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )
        with self.assertRaisesRegex(
            ValueError, 'limit must be a non-negative integer.'
        ):
            task.set_gpu_limit('\u0662')

    @parameterized.parameters(
        {'limit': None},
        {'limit': ['1']},
        {'limit': {'count': 1}},
    )
    def test_set_accelerator_limit_invalid_keeps_previous_limit(self, limit):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )
        task.set_accelerator_limit(4)

        with self.assertRaisesRegex(
            ValueError, 'limit must be a non-negative integer.'
        ):
            task.set_accelerator_limit(limit)

        self.assertEqual('4', task.container_spec.resources.accelerator_count)

    @parameterized.parameters(
        {
            'memory': '1E',
            'expected_memory': '1E',
        },
        {
            'memory': '15Ei',
            'expected_memory': '15Ei',
        },
        {
            'memory': '2P',
            'expected_memory': '2P',
        },
        {
            'memory': '25Pi',
            'expected_memory': '25Pi',
        },
        {
            'memory': '3T',
            'expected_memory': '3T',
        },
        {
            'memory': '35Ti',
            'expected_memory': '35Ti',
        },
        {
            'memory': '4G',
            'expected_memory': '4G',
        },
        {
            'memory': '45Gi',
            'expected_memory': '45Gi',
        },
        {
            'memory': '5M',
            'expected_memory': '5M',
        },
        {
            'memory': '55Mi',
            'expected_memory': '55Mi',
        },
        {
            # Kubernetes only reads the lowercase kilobyte suffix, so the
            # historic "K" is rewritten instead of reaching the cluster.
            'memory': '6K',
            'expected_memory': '6k',
        },
        {
            'memory': '6k',
            'expected_memory': '6k',
        },
        {
            'memory': '65Ki',
            'expected_memory': '65Ki',
        },
        {
            'memory': '7000',
            'expected_memory': '7000',
        },
        {
            'memory': '1.5Gi',
            'expected_memory': '1.5Gi',
        },
        {
            'memory': '2.5G',
            'expected_memory': '2.5G',
        },
        {
            'memory': '0.5',
            'expected_memory': '0.5',
        },
        {
            'memory': '500m',
            'expected_memory': '500m',
        },
        {
            'memory': '1e3',
            'expected_memory': '1e3',
        },
    )
    def test_set_memory_limit(self, memory: str, expected_memory: str):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )
        task.set_memory_request(memory)
        self.assertEqual(
            expected_memory, task.container_spec.resources.memory_request
        )
        task.set_memory_limit(memory)
        self.assertEqual(
            expected_memory, task.container_spec.resources.memory_limit
        )

    @parameterized.parameters(
        {'memory': '1GB'},
        {'memory': '1gi'},
        {'memory': '1KI'},
        {'memory': '512 Mi'},
        {'memory': '-1Gi'},
        {'memory': 'Gi'},
        {'memory': '1..5Gi'},
        {'memory': ''},
    )
    def test_set_memory_limit_invalid(self, memory: str):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )
        with self.assertRaisesRegex(ValueError, 'Invalid memory string'):
            task.set_memory_limit(memory)
        with self.assertRaisesRegex(ValueError, 'Invalid memory string'):
            task.set_memory_request(memory)

    def test_set_accelerator_type_with_type_only(self):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )
        task.set_accelerator_type('NVIDIA_TESLA_K80')
        self.assertEqual(
            structures.ResourceSpec(
                accelerator_type='NVIDIA_TESLA_K80', accelerator_count='1'
            ),
            task.container_spec.resources,
        )

    def test_set_accelerator_type_with_accelerator_count(self):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )
        task.set_accelerator_limit('4').set_accelerator_type('TPU_V3')
        self.assertEqual(
            structures.ResourceSpec(
                accelerator_type='TPU_V3', accelerator_count='4'
            ),
            task.container_spec.resources,
        )

    def test_set_env_variable(self):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )
        task.set_env_variable('env_name', 'env_value')
        self.assertEqual({'env_name': 'env_value'}, task.container_spec.env)

    def test_set_env_variable_rejects_pipeline_channels(self):

        @dsl.component
        def emit() -> str:
            return 'x'

        @dsl.component
        def show():
            pass

        cases = {
            'direct': lambda stage, item, out: stage,
            'direct loop item': lambda stage, item, out: item,
            'direct task output': lambda stage, item, out: out,
            'parameter': lambda stage, item, out: f'env-{stage}',
            'loop item': lambda stage, item, out: f'env-{item}',
            'task output': lambda stage, item, out: f'env-{out}',
        }
        for case, make_value in cases.items():
            with self.subTest(case):
                with self.assertRaisesRegex(
                    ValueError, 'set_env_variable only supports static values'
                ):

                    @dsl.pipeline
                    def my_pipeline(stage: str = 'dev'):
                        upstream = emit()
                        with dsl.ParallelFor(['a', 'b']) as item:
                            show().set_env_variable(
                                'TARGET',
                                make_value(stage, item, upstream.output),
                            )

    def test_set_env_variable_rejects_oneof(self):

        @dsl.component
        def emit() -> str:
            return 'x'

        @dsl.component
        def show():
            pass

        with self.assertRaisesRegex(
            ValueError, 'set_env_variable only supports static values'
        ):

            @dsl.pipeline
            def my_pipeline(stage: str = 'dev'):
                with dsl.If(stage == 'dev'):
                    first = emit()
                with dsl.Else():
                    second = emit()
                show().set_env_variable(
                    'TARGET', dsl.OneOf(first.output, second.output)
                )

    def test_set_env_variable_keeps_static_values(self):

        @dsl.component
        def show():
            pass

        for value in ['', 'env-{{literal}}']:
            with self.subTest(value=value):

                @dsl.pipeline
                def my_pipeline():
                    show().set_env_variable('TARGET', value)

                executors = my_pipeline.pipeline_spec.deployment_spec[
                    'executors'
                ]
                env = executors['exec-show']['container']['env'][0]
                self.assertEqual('TARGET', env['name'])
                # An empty value is omitted from the compiled spec.
                self.assertEqual(value, dict(env).get('value', ''))

    def test_set_debug_pause_after_only(self):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )
        task.set_debug_pause(after=True)
        self.assertEqual(
            {'KFP_DEBUG_PAUSE_AFTER': 'true'}, task.container_spec.env
        )

    def test_set_debug_pause_before_only(self):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )
        task.set_debug_pause(before=True)
        self.assertEqual(
            {'KFP_DEBUG_PAUSE_BEFORE': 'true'}, task.container_spec.env
        )

    def test_set_debug_pause_before_and_after(self):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )
        task.set_debug_pause(before=True, after=True)
        self.assertEqual(
            {
                'KFP_DEBUG_PAUSE_BEFORE': 'true',
                'KFP_DEBUG_PAUSE_AFTER': 'true',
            },
            task.container_spec.env,
        )

    def test_set_debug_pause_on_error(self):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )
        task.set_debug_pause(on_error=True)
        self.assertEqual(
            {'KFP_DEBUG_PAUSE_ON_ERROR': 'true'}, task.container_spec.env
        )

    def test_set_debug_pause_on_error_with_after_false(self):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )
        task.set_debug_pause(on_error=True, after=False)
        self.assertEqual(
            {'KFP_DEBUG_PAUSE_ON_ERROR': 'true'}, task.container_spec.env
        )

    def test_set_debug_pause_raises_when_no_barrier(self):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )
        with self.assertRaisesRegex(
            ValueError,
            r"At least one of 'before', 'after' or 'on_error' must be",
        ):
            task.set_debug_pause()

    def test_set_retry_invalid_policy_raises(self):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )
        with self.assertRaisesRegex(ValueError, 'Invalid retry policy'):
            task.set_retry(num_retries=1, policy='BadValue')

    def test_set_retry_valid_policies(self):
        for policy in ('Always', 'OnFailure', 'OnError', 'OnTransientError'):
            task = pipeline_task.PipelineTask(
                component_spec=structures.ComponentSpec.from_yaml_documents(
                    V2_YAML
                ),
                args={'input1': 'value'},
            )
            task.set_retry(num_retries=2, policy=policy)
            self.assertEqual(task._task_spec.retry_policy.policy, policy)

    @parameterized.parameters(
        ({'num_retries': -1}, 'num_retries must be non-negative, got -1'),
        (
            {'num_retries': 1, 'backoff_factor': -2.0},
            'backoff_factor must be non-negative, got -2.0',
        ),
    )
    def test_set_retry_negative_values_raise(self, kwargs, message):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )
        with self.assertRaisesRegex(ValueError, message):
            task.set_retry(**kwargs)
        self.assertIsNone(task._task_spec.retry_policy)

    def test_set_retry_zero_values_allowed(self):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )
        task.set_retry(num_retries=0, backoff_factor=0)
        self.assertEqual(task._task_spec.retry_policy.max_retry_count, 0)

    def test_set_display_name(self):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )
        task.set_display_name('test_name')
        self.assertEqual('test_name', task._task_spec.display_name)

    def test_set_display_name_rejects_pipeline_channels(self):

        @dsl.component
        def emit() -> str:
            return 'x'

        @dsl.component
        def show():
            pass

        cases = {
            'direct parameter': lambda stage, item, out: stage,
            'direct loop item': lambda stage, item, out: item,
            'direct task output': lambda stage, item, out: out,
            'f-string parameter': lambda stage, item, out: f'run {stage}',
            'f-string loop item': lambda stage, item, out: f'train {item}',
            'loop item field': lambda stage, item, out: f'train {item.a}',
            'f-string task output': lambda stage, item, out: f'step {out}',
            'concatenation': lambda stage, item, out: 'a ' + str(stage) + ' b',
            'format': lambda stage, item, out: 'run {}'.format(stage),
            'two channels': lambda stage, item, out: f'{stage}-{out}',
        }
        for case, make_name in cases.items():
            with self.subTest(case):
                with self.assertRaisesRegex(
                    ValueError, 'set_display_name only supports static values'
                ):

                    @dsl.pipeline
                    def my_pipeline(stage: str = 'dev'):
                        upstream = emit()
                        with dsl.ParallelFor([{'a': '1'}]) as item:
                            show().set_display_name(
                                make_name(stage, item, upstream.output)
                            )

    def test_set_display_name_rejects_oneof(self):

        @dsl.component
        def emit() -> str:
            return 'x'

        @dsl.component
        def show():
            pass

        with self.assertRaisesRegex(
            ValueError, 'set_display_name only supports static values'
        ):

            @dsl.pipeline
            def my_pipeline(stage: str = 'dev'):
                with dsl.If(stage == 'dev'):
                    first = emit()
                with dsl.Else():
                    second = emit()
                show().set_display_name(dsl.OneOf(first.output, second.output))

    def test_set_display_name_keeps_static_values(self):

        @dsl.component
        def show():
            pass

        for name in ['train', 'train {{literal}}', 'train {item}']:
            with self.subTest(name=name):

                @dsl.pipeline
                def my_pipeline():
                    show().set_display_name(name)

                tasks = my_pipeline.pipeline_spec.root.dag.tasks
                self.assertEqual(name, tasks['show'].task_info.name)

    def test_set_cpu_limit_on_pipeline_should_raise(self):

        @dsl.component
        def comp():
            print('hello')

        @dsl.pipeline
        def graph():
            comp()
            comp()

        with self.assertRaisesRegex(
            ValueError,
            r'set_cpu_limit can only be used on single-step components',
        ):

            @dsl.pipeline
            def my_pipeline():
                graph().set_cpu_limit('1')


class TestPlatformSpecificFunctionality(unittest.TestCase):
    def test_platform_config_to_platform_spec(self):

        @dsl.component
        def comp():
            pass

        @dsl.pipeline
        def my_pipeline():
            t = comp()
            t.platform_config = {'platform1': {'feature': [1, 2, 3]}}
            with self.assertRaisesRegex(
                ValueError,
                r"Can only access '\.platform_spec' property on tasks created from pipelines\. Use '\.platform_config' for tasks created from primitive components\.",
            ):
                t.platform_spec


class TestTaskInFinalState(unittest.TestCase):
    """Tests PipelineTask in the state FINAL.

    Many properties and methods will be blocked.

    Also tests that the .output and .outputs behavior behaves as
    expected when the outputs are values, not placeholders, as will be
    the case when PipelineTask is in the state FINAL.
    """

    def test_output_property(self):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )
        task.state = pipeline_task.TaskState.FINAL
        task._outputs = {'Output': 1}
        self.assertEqual(task.output, 1)
        self.assertEqual(task.outputs['Output'], 1)

    def test_outputs_property(self):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )
        task.state = pipeline_task.TaskState.FINAL
        task._outputs = {
            'int_output': 1,
            'str_output': 'foo',
            'dataset_output': dsl.Dataset(
                name='dataset_output',
                uri='foo/bar/dataset_output',
                metadata={'key': 'value'},
            ),
        }
        self.assertEqual(task.outputs['int_output'], 1)
        self.assertEqual(task.outputs['str_output'], 'foo')
        assert_artifacts_equal(
            self,
            task.outputs['dataset_output'],
            dsl.Dataset(
                name='dataset_output',
                uri='foo/bar/dataset_output',
                metadata={'key': 'value'},
            ),
        )

    def test_platform_spec_property(self):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )
        task.state = pipeline_task.TaskState.FINAL
        with self.assertRaisesRegex(
            Exception,
            r'Platform-specific features are not supported for local execution\.',
        ):
            task.platform_spec

    def test_name_property(self):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )
        task.state = pipeline_task.TaskState.FINAL
        self.assertEqual(task.name, 'component1')

    def test_inputs_property(self):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )
        task.state = pipeline_task.TaskState.FINAL
        self.assertEqual(task.inputs, {'input1': 'value'})

    def test_dependent_tasks_property(self):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )
        task.state = pipeline_task.TaskState.FINAL
        with self.assertRaisesRegex(
            Exception,
            r'Task has no dependent tasks since it is executed independently\.',
        ):
            task.dependent_tasks

    def test_sampling_of_task_configuration_methods(self):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )
        task.state = pipeline_task.TaskState.FINAL
        with self.assertRaisesRegex(
            Exception,
            r"Task configuration methods are not supported for local execution\. Got call to '\.set_caching_options\(\)'\.",
        ):
            task.set_caching_options(enable_caching=True)
        with self.assertRaisesRegex(
            Exception,
            r"Task configuration methods are not supported for local execution\. Got call to '\.set_env_variable\(\)'\.",
        ):
            task.set_env_variable(name='foo', value='BAR')
        with self.assertRaisesRegex(
            Exception,
            r"Task configuration methods are not supported for local execution\. Got call to '\.ignore_upstream_failure\(\)'\.",
        ):
            task.ignore_upstream_failure()

    def test_after_rejects_invalid_dependency_type(self):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )

        with self.assertRaisesRegex(
            ValueError,
            r'PipelineTask\.after\(\) only supports PipelineTask and dsl\.ExitHandler dependencies\. Got str\.',
        ):
            task.after('not-a-task')

        self.assertEqual(task.dependent_tasks, [])

    def test_after_rejects_self_dependency(self):
        task = pipeline_task.PipelineTask(
            component_spec=structures.ComponentSpec.from_yaml_documents(
                V2_YAML
            ),
            args={'input1': 'value'},
        )

        with self.assertRaisesRegex(
            ValueError,
            r'cannot depend on itself',
        ):
            task.after(task)

        self.assertEqual(task.dependent_tasks, [])

    def test_after_rejects_self_dependency_among_other_tasks(self):
        component_spec = structures.ComponentSpec.from_yaml_documents(V2_YAML)
        task = pipeline_task.PipelineTask(
            component_spec=component_spec, args={'input1': 'value'}
        )
        first = pipeline_task.PipelineTask(
            component_spec=component_spec, args={'input1': 'value'}
        )
        first._task_spec.name = 'first-task'
        other = pipeline_task.PipelineTask(
            component_spec=component_spec, args={'input1': 'value'}
        )
        other._task_spec.name = 'other-task'

        task.after(first)
        run_after_before = list(task._run_after)
        dependent_tasks_before = list(task.dependent_tasks)

        with self.assertRaisesRegex(ValueError, r'cannot depend on itself'):
            task.after(other, task)

        self.assertEqual(task._run_after, run_after_before)
        self.assertEqual(task.dependent_tasks, dependent_tasks_before)
        self.assertEqual(task._run_after, ['first-task'])
        self.assertEqual(task.dependent_tasks, ['first-task'])

    def test_after_accepts_a_different_task(self):
        component_spec = structures.ComponentSpec.from_yaml_documents(V2_YAML)
        task = pipeline_task.PipelineTask(
            component_spec=component_spec, args={'input1': 'value'}
        )
        other = pipeline_task.PipelineTask(
            component_spec=component_spec, args={'input1': 'value'}
        )
        other._task_spec.name = 'other-task'

        result = task.after(other)

        self.assertIs(result, task)
        self.assertEqual(task.dependent_tasks, ['other-task'])


def assert_artifacts_equal(
    test_class: unittest.TestCase,
    a1: dsl.Artifact,
    a2: dsl.Artifact,
) -> None:
    test_class.assertEqual(a1.name, a2.name)
    test_class.assertEqual(a1.uri, a2.uri)
    test_class.assertEqual(a1.metadata, a2.metadata)
    test_class.assertEqual(a1.schema_title, a2.schema_title)
    test_class.assertEqual(a1.schema_version, a2.schema_version)
    test_class.assertIsInstance(a1, type(a2))


if __name__ == '__main__':
    unittest.main()
