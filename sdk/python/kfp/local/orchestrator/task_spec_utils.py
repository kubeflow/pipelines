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
"""Task-spec adaptation helpers for local DAG orchestration."""

from typing import Any, Dict, List, Optional, Tuple

from kfp.local import io
from kfp.pipeline_spec import pipeline_spec_pb2

from .orchestrator_utils import OrchestratorUtils


def get_artifact_iterator_items(
    task_spec: pipeline_spec_pb2.PipelineTaskSpec,
    io_store: io.IOStore,
    task_name: str,
) -> Tuple[List[Any], str, int]:
    """Resolve items for an artifact iterator."""
    artifact_iter = task_spec.artifact_iterator
    items_spec = artifact_iter.items
    artifact_item_input = artifact_iter.item_input

    if not items_spec.input_artifact:
        raise ValueError(f'Unknown artifact items type for task {task_name}')

    artifact_name = items_spec.input_artifact
    items = None
    if '-' in artifact_name:
        actual_name = artifact_name.replace('pipelinechannel--', '')
        parts = actual_name.rsplit('-', 1)
        if len(parts) == 2:
            producer_task = parts[0]
            output_key = parts[1]
            try:
                items = io_store.get_task_output(producer_task, output_key)
            except ValueError:
                try:
                    items = io_store.get_parent_input(artifact_name)
                except ValueError:
                    items = io_store.get_parent_input(actual_name)
        else:
            items = io_store.get_parent_input(artifact_name)
    else:
        items = io_store.get_parent_input(artifact_name)

    parallelism_limit = 0
    if task_spec.HasField('iterator_policy'):
        parallelism_limit = task_spec.iterator_policy.parallelism_limit

    return items, artifact_item_input, parallelism_limit


def create_parameter_loop_iteration_task_spec(
    original_task_spec: pipeline_spec_pb2.PipelineTaskSpec,
    iteration_key: str,
) -> pipeline_spec_pb2.PipelineTaskSpec:
    """Bind the item through IOStore so runtime data stays runtime data."""
    iteration_task_spec = pipeline_spec_pb2.PipelineTaskSpec()
    iteration_task_spec.CopyFrom(original_task_spec)
    item_input = original_task_spec.parameter_iterator.item_input
    iteration_task_spec.ClearField('parameter_iterator')

    # Only the iterator's declared input changes. Other parameters can
    # refer to unrelated task outputs or to items from enclosing loops.
    parameters = iteration_task_spec.inputs.parameters
    if item_input:
        parameters[item_input].component_input_parameter = iteration_key
        for binding in parameters.values():
            if binding.component_input_parameter == item_input:
                binding.component_input_parameter = iteration_key

    return iteration_task_spec


def create_artifact_loop_iteration_task_spec(
    original_task_spec: pipeline_spec_pb2.PipelineTaskSpec,
    iteration_index: int,
    loop_task_name: str,
    artifact_item_input: str,
) -> pipeline_spec_pb2.PipelineTaskSpec:
    """Create a modified task spec for one artifact-iterator iteration."""
    iteration_task_spec = pipeline_spec_pb2.PipelineTaskSpec()
    iteration_task_spec.CopyFrom(original_task_spec)

    iteration_task_spec.ClearField('parameter_iterator')
    iteration_task_spec.ClearField('artifact_iterator')

    for input_spec in iteration_task_spec.inputs.artifacts.values():
        if input_spec.HasField('component_input_artifact'):
            artifact_name = input_spec.component_input_artifact
            if (
                artifact_name == artifact_item_input
                or artifact_name.endswith('-loop-item')
                or f'{loop_task_name}-loop-item' in artifact_name
            ):
                iteration_key = f'{artifact_name}-iteration-{iteration_index}'
                input_spec.component_input_artifact = iteration_key

    return iteration_task_spec


def build_nested_dag_arguments(
    task_name: str,
    task_spec: pipeline_spec_pb2.PipelineTaskSpec,
    component_spec: pipeline_spec_pb2.ComponentSpec,
    io_store: io.IOStore,
) -> Dict[str, Any]:
    """Build arguments for a nested DAG task from the current IO store."""
    # Resolve the task's explicit bindings, including artifacts such as a
    # static artifact list, even when it binds no parameters.
    task_arguments = OrchestratorUtils.make_task_arguments(
        task_spec.inputs, io_store
    )
    # Leave defaults to the child DAG so it can distinguish an omitted
    # argument from an explicit value containing the same placeholder text.
    for input_name, spec in component_spec.input_definitions.parameters.items():
        if input_name not in task_arguments and not spec.HasField(
            'default_value'
        ):
            try:
                parent_value = io_store.get_parent_input(input_name)
                task_arguments[input_name] = parent_value
            except Exception:
                pass

    iteration_index = _get_iteration_index(task_name)
    for input_name in component_spec.input_definitions.artifacts:
        if input_name not in task_arguments:
            try:
                if iteration_index is not None:
                    iteration_key = f'{input_name}-iteration-{iteration_index}'
                    try:
                        parent_value = io_store.get_parent_input(iteration_key)
                        task_arguments[input_name] = parent_value
                        continue
                    except Exception:
                        pass
                parent_value = io_store.get_parent_input(input_name)
                task_arguments[input_name] = parent_value
            except Exception:
                pass

    return task_arguments


def get_nested_pipeline_resource_name(
    task_name: str,
    pipeline_resource_name: str,
) -> str:
    """Build the pipeline resource name for a nested DAG task."""
    if '-iteration-' in task_name:
        return f'{pipeline_resource_name}/{task_name}'
    return pipeline_resource_name


def _get_iteration_index(task_name: str) -> Optional[int]:
    if '-iteration-' not in task_name:
        return None
    try:
        return int(task_name.split('-iteration-')[-1])
    except ValueError:
        return None
