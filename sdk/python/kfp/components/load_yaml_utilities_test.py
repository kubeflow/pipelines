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
"""Tests for public IR component loaders and unsupported legacy formats."""

import os
import tempfile
import unittest
from typing import NamedTuple, Optional
from unittest import mock

import yaml
from absl.testing import parameterized

from kfp import compiler, components, dsl
from kfp.dsl import base_component, placeholders


@dsl.container_component
def round_trip_component(
    dataset: dsl.Input[dsl.Dataset],
    model: dsl.Output[dsl.Model],
    count: dsl.OutputPath(int),
    message: str = 'hello',
    enabled: bool = False,
    number: int = 7,
    fraction: float = 1.5,
    items: list = ['a', 2],
    config: dict = {'key': True},
    optional_dataset: Optional[dsl.Input[dsl.Dataset]] = None,
):
    return dsl.ContainerSpec(
        image='alpine',
        command=['echo'],
        args=[
            message,
            enabled,
            number,
            fraction,
            items,
            config,
            dataset.path,
            dataset.uri,
            model.path,
            model.uri,
            count,
            dsl.PIPELINE_TASK_EXECUTOR_INPUT_PLACEHOLDER,
            dsl.IfPresentPlaceholder(
                input_name='optional_dataset',
                then=[
                    dsl.ConcatPlaceholder(['--dataset=', optional_dataset.uri])
                ],
                else_=['--no-dataset'],
            ),
        ],
    )


class LoadYamlTests(parameterized.TestCase):
    def load(self, entrypoint, text, directory):
        if entrypoint == 'text':
            return components.load_component_from_text(text)
        if entrypoint == 'file':
            path = os.path.join(directory, 'input.yaml')
            with open(path, 'w') as f:
                f.write(text)
            return components.load_component_from_file(path)
        response = mock.Mock(content=text.encode('utf-8'))
        url = 'https://example.com/component.yaml'
        auth = ('user', 'password')
        with mock.patch(
            'kfp.components.load_yaml_utilities.requests.get',
            return_value=response,
        ) as get:
            try:
                return components.load_component_from_url(url, auth=auth)
            finally:
                get.assert_called_once_with(url, auth=auth)
                response.raise_for_status.assert_called_once_with()

    @parameterized.product(
        entrypoint=['text', 'file', 'url'],
        definition=[
            """name: legacy-container
inputs:
- {name: message, type: String, default: hello}
implementation:
  container:
    image: alpine
    command: [echo]
    args:
    - {inputValue: message}
""",
            """name: legacy-graph
implementation:
  graph:
    tasks: {}
    outputValues: {}
""",
            # Shapes that crashed the removed v1 loader (#13756, #13745,
            # #13781) now get the same rejection.
            """name: legacy-yaml-boolean-input-name
inputs:
- {name: on, type: String}
implementation:
  container:
    image: alpine
    command: [echo, {inputValue: on}]
""",
            """name: legacy-empty-output-type
outputs:
- {name: out, type: ''}
implementation:
  container:
    image: alpine
    command: [sh, -c, 'echo hi > $0', {outputPath: out}]
""",
            """name: legacy-if-placeholder-with-else
inputs:
- {name: x, type: String, optional: true}
implementation:
  container:
    image: alpine
    command:
    - if:
        cond: {isPresent: x}
        then: [--x, {inputValue: x}]
        else: [--no-x]
""",
            """apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  generateName: legacy-workflow-
spec:
  entrypoint: echo
  templates:
  - name: echo
    container:
      image: alpine
      command: [echo, hello]
""",
        ],
    )
    def test_legacy_formats_rejected(self, entrypoint, definition):
        with tempfile.TemporaryDirectory() as directory:
            with self.assertRaisesRegex(
                ValueError, 'PipelineSpec IR.*before upgrading'
            ):
                self.load(entrypoint, definition, directory)

    @parameterized.product(entrypoint=['text', 'file', 'url'])
    def test_container_component_round_trip(self, entrypoint):
        with tempfile.TemporaryDirectory() as directory:
            path = os.path.join(directory, 'compiled.yaml')
            compiler.Compiler().compile(round_trip_component, path)
            with open(path) as f:
                loaded = self.load(entrypoint, f.read(), directory)

            self.assertEqual(
                loaded.pipeline_spec, round_trip_component.pipeline_spec
            )
            spec = loaded.component_spec
            self.assertEqual(
                spec.inputs, round_trip_component.component_spec.inputs
            )
            self.assertEqual(
                spec.outputs, round_trip_component.component_spec.outputs
            )
            self.assertEqual(
                spec.inputs['dataset'].type, 'system.Dataset@0.0.1'
            )
            self.assertTrue(spec.inputs['optional_dataset'].optional)
            self.assertEqual(spec.outputs['model'].type, 'system.Model@0.0.1')
            self.assertEqual(spec.outputs['count'].type, 'Integer')
            for name, expected in {
                'message': 'hello',
                'enabled': False,
                'number': 7,
                'fraction': 1.5,
                'items': ['a', 2],
                'config': {'key': True},
            }.items():
                self.assertEqual(spec.inputs[name].default, expected)
                self.assertTrue(spec.inputs[name].optional)
            self.assertEqual(
                spec.implementation.container.args,
                [
                    placeholders.convert_command_line_element_to_string(arg)
                    for arg in round_trip_component.component_spec.implementation.container.args
                ],
            )
            compiler.Compiler().compile(loaded, path)
            reloaded = components.load_component_from_file(path)
            self.assertEqual(reloaded.pipeline_spec, loaded.pipeline_spec)
            self.assertEqual(reloaded.component_spec, spec)

    def test_same_name_pipeline_round_trip(self) -> None:
        @dsl.component
        def train(data: str, label: str) -> str:
            return data + label

        @dsl.component
        def preprocess(text: str) -> str:
            return text.strip()

        @dsl.pipeline(name='train')
        def multi(data: str, label: str) -> str:
            return train(data=preprocess(text=data).output, label=label).output

        @dsl.pipeline(name='train')
        def renamed(text: str, label: str) -> str:
            return train(data=text, label=label).output

        @dsl.pipeline(name='train')
        def swapped(data: str, label: str) -> str:
            return train(data=label, label=data).output

        @dsl.pipeline(name='train')
        def nested(source: str, label: str) -> str:
            return renamed(text=source, label=label).output

        @dsl.pipeline(name='train')
        def dropped(data: str, label: str) -> None:
            train(data=data, label=label)

        @dsl.pipeline(name='train')
        def retry(data: str, label: str) -> str:
            return train(data=data, label=label).set_retry(num_retries=3).output

        @dsl.pipeline(name='train')
        def uncached(data: str, label: str) -> str:
            return (
                train(data=data, label=label).set_caching_options(False).output
            )

        pair = NamedTuple('Pair', [('left', str), ('right', str)])

        @dsl.component
        def split() -> pair:
            return 'a', 'b'

        @dsl.pipeline(name='split')
        def reordered() -> pair:
            result = split()
            return pair(result.outputs['right'], result.outputs['left'])

        for case, pipeline in {
            'multiple tasks': multi,
            'renamed input': renamed,
            'swapped inputs': swapped,
            'nested pipeline': nested,
            'dropped output': dropped,
            'retry policy': retry,
            'disabled caching': uncached,
            'swapped outputs': reordered,
        }.items():
            with self.subTest(case):
                self._assert_pipeline_round_trip(pipeline)

    def _assert_pipeline_round_trip(
        self, pipeline: base_component.BaseComponent
    ) -> None:
        with tempfile.TemporaryDirectory() as directory:
            path = os.path.join(directory, 'pipeline.yaml')
            compiler.Compiler().compile(pipeline, path)
            loaded = components.load_component_from_file(path)
            spec = loaded.component_spec
            self.assertEqual(spec.inputs, pipeline.component_spec.inputs)
            self.assertEqual(spec.outputs, pipeline.component_spec.outputs)
            self.assertEqual(spec.implementation.graph, pipeline.pipeline_spec)

            # Reusing the loaded component exercises its implementation.
            # Compiling it directly would just copy the original YAML.
            @dsl.pipeline
            def wrapper() -> None:
                args = {
                    name: name for name in pipeline.component_spec.inputs or {}
                }
                loaded(**args)

            compiler.Compiler().compile(wrapper, path)
            recompiled = components.load_component_from_file(path).pipeline_spec
            task = recompiled.root.dag.tasks[pipeline.name]
            self.assertEqual(
                recompiled.components[task.component_ref.name].dag,
                pipeline.pipeline_spec.root.dag,
            )

    @parameterized.product(entrypoint=['text', 'file', 'url'])
    def test_pipeline_with_platform_spec_round_trip(self, entrypoint):

        @dsl.pipeline
        def pipeline(
            dataset: dsl.Input[dsl.Dataset], message: str = 'hello'
        ) -> dsl.Model:
            task = round_trip_component(dataset=dataset, message=message)
            task.set_env_variable('MESSAGE', 'test')
            task.platform_config['kubernetes'] = {
                'podMetadata': {'labels': {'test': 'round-trip'}}
            }
            return task.outputs['model']

        with tempfile.TemporaryDirectory() as directory:
            path = os.path.join(directory, 'compiled.yaml')
            compiler.Compiler().compile(pipeline, path)
            with open(path) as f:
                text = f.read()
            self.assertLen(list(yaml.safe_load_all(text)), 2)
            loaded = self.load(entrypoint, text, directory)
            self.assertEqual(loaded.pipeline_spec, pipeline.pipeline_spec)
            self.assertEqual(loaded.platform_spec, pipeline.platform_spec)
            self.assertEqual(
                loaded.component_spec.inputs, pipeline.component_spec.inputs
            )
            self.assertEqual(
                loaded.component_spec.outputs, pipeline.component_spec.outputs
            )
            compiler.Compiler().compile(loaded, path)
            reloaded = components.load_component_from_file(path)
            self.assertEqual(reloaded.pipeline_spec, loaded.pipeline_spec)
            self.assertEqual(reloaded.platform_spec, loaded.platform_spec)

    def test_gcs_url(self):
        response = mock.Mock(content=b'not a pipeline')
        with (
            mock.patch(
                'kfp.components.load_yaml_utilities.requests.get',
                return_value=response,
            ) as get,
            mock.patch(
                'kfp.components.load_yaml_utilities.load_component_from_text'
            ) as load,
        ):
            components.load_component_from_url('gs://bucket/component.yaml')
        get.assert_called_once_with(
            'https://storage.googleapis.com/bucket/component.yaml', auth=None
        )
        load.assert_called_once_with('not a pipeline')

    def test_http_error_is_not_loaded(self):
        response = mock.Mock()
        response.raise_for_status.side_effect = RuntimeError('HTTP error')
        with mock.patch(
            'kfp.components.load_yaml_utilities.requests.get',
            return_value=response,
        ):
            with self.assertRaisesRegex(RuntimeError, 'HTTP error'):
                components.load_component_from_url(
                    'https://example.com/component.yaml'
                )


if __name__ == '__main__':
    unittest.main()
