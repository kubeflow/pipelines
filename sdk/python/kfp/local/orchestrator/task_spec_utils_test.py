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
"""Tests for task_spec_utils.py."""

import unittest

from kfp.local import io
from kfp.local.orchestrator import task_spec_utils
from kfp.pipeline_spec import pipeline_spec_pb2


def _artifact_loop_task(channel: str) -> pipeline_spec_pb2.PipelineTaskSpec:
    task_spec = pipeline_spec_pb2.PipelineTaskSpec()
    task_spec.artifact_iterator.items.input_artifact = channel
    task_spec.artifact_iterator.item_input = f'{channel}-loop-item'
    return task_spec


class GetArtifactIteratorItemsTest(unittest.TestCase):
    def test_nested_pipeline_input_is_found_through_its_binding(self):
        # A nested pipeline looping over its own artifact-list input: the loop
        # reads 'pipelinechannel--models', which is bound to the parent input
        # 'models' (https://github.com/kubeflow/pipelines/issues/16331).
        task_spec = _artifact_loop_task('pipelinechannel--models')
        task_spec.inputs.artifacts[
            'pipelinechannel--models'
        ].component_input_artifact = 'models'
        store = io.IOStore()
        store.put_parent_input('models', ['model-a', 'model-b'])

        items, item_input, parallelism = (
            task_spec_utils.get_artifact_iterator_items(
                task_spec, store, 'for-loop-1'
            )
        )

        self.assertEqual(items, ['model-a', 'model-b'])
        self.assertEqual(item_input, 'pipelinechannel--models-loop-item')
        self.assertEqual(parallelism, 0)

    def test_upstream_task_output_is_still_found(self):
        # Existing behaviour: a channel named after a producer task and output
        # key is read from that task's outputs.
        task_spec = _artifact_loop_task('pipelinechannel--make-m')
        store = io.IOStore()
        store.put_task_output('make', 'm', ['model-a'])

        items, _, _ = task_spec_utils.get_artifact_iterator_items(
            task_spec, store, 'for-loop-1'
        )

        self.assertEqual(items, ['model-a'])


if __name__ == '__main__':
    unittest.main()
