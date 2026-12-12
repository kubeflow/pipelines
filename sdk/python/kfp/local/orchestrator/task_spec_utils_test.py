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
"""Tests for task_spec_utils."""

import unittest

from kfp.local.orchestrator import task_spec_utils
from kfp.pipeline_spec import pipeline_spec_pb2


def _loop_task_spec() -> pipeline_spec_pb2.PipelineTaskSpec:
    spec = pipeline_spec_pb2.PipelineTaskSpec()
    spec.parameter_iterator.item_input = 'items-loop-item'

    loop_input = spec.inputs.parameters['items-loop-item']
    loop_input.component_input_parameter = 'items-loop-item'

    outer_input = spec.inputs.parameters['a']
    outer_input.task_output_parameter.producer_task = 'outer'
    outer_input.task_output_parameter.output_parameter_key = 'Output'

    return spec


class CreateParameterLoopIterationTaskSpecTest(unittest.TestCase):
    def test_loop_item_is_substituted(self):
        spec = task_spec_utils.create_parameter_loop_iteration_task_spec(
            _loop_task_spec(), 'one', 'items'
        )

        loop_input = spec.inputs.parameters['items-loop-item']
        self.assertTrue(loop_input.HasField('runtime_value'))
        self.assertEqual(loop_input.runtime_value.constant.string_value, 'one')

    def test_outer_task_output_is_left_untouched(self):
        spec = task_spec_utils.create_parameter_loop_iteration_task_spec(
            _loop_task_spec(), 'one', 'items'
        )

        outer_input = spec.inputs.parameters['a']
        self.assertTrue(outer_input.HasField('task_output_parameter'))
        self.assertEqual(
            outer_input.task_output_parameter.producer_task, 'outer'
        )
        self.assertEqual(
            outer_input.task_output_parameter.output_parameter_key, 'Output'
        )
