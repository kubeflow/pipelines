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
"""Utilities for constructing the ExecutorInput message."""

import datetime
import os
from typing import Any, Dict, List, Mapping, Union

from google.protobuf import json_format, struct_pb2

from kfp import dsl
from kfp.compiler import pipeline_spec_builder
from kfp.dsl import utils
from kfp.local import executor_output_utils
from kfp.pipeline_spec import pipeline_spec_pb2

_EXECUTOR_OUTPUT_FILE = 'executor_output.json'


def construct_executor_input(
    component_spec: pipeline_spec_pb2.ComponentSpec,
    arguments: Dict[str, Any],
    task_root: str,
    block_input_artifact: bool,
) -> pipeline_spec_pb2.ExecutorInput:
    """Constructs the executor input message for a task execution."""
    input_parameter_keys = list(
        component_spec.input_definitions.parameters.keys()
    )
    # need to also add injected input parameters for f-string
    # exclude declared input artifact keys because optional artifacts may be
    # present in arguments with a None value
    input_parameter_keys += [
        k
        for k, v in arguments.items()
        if (
            not isinstance(v, dsl.Artifact)
            and k not in component_spec.input_definitions.artifacts
        )
    ]
    provided_input_artifact_keys = {
        artifact_name
        for artifact_name in component_spec.input_definitions.artifacts.keys()
        if artifact_name in arguments and arguments[artifact_name] is not None
    }
    if provided_input_artifact_keys and block_input_artifact:
        raise ValueError(
            'Input artifacts are not yet supported for local execution. '
            f'Got: {sorted(provided_input_artifact_keys)}'
        )

    inputs = pipeline_spec_pb2.ExecutorInput.Inputs(
        parameter_values=_input_parameter_values(
            input_parameter_keys,
            arguments,
            component_spec.input_definitions.parameters,
        ),
        # input artifact constants are not supported yet,
        # except when passed from an upstream output or parent component input
        artifacts={
            artifact_name: dsl_artifact_to_artifact_list(
                arguments[artifact_name]
            )
            for artifact_name, _ in component_spec.input_definitions.artifacts.items()
            if artifact_name in provided_input_artifact_keys
        },
    )

    output_parameter_keys = list(
        component_spec.output_definitions.parameters.keys()
    )
    outputs = pipeline_spec_pb2.ExecutorInput.Outputs(
        parameters={
            param_name: pipeline_spec_pb2.ExecutorInput.OutputParameter(
                output_file=os.path.join(task_root, param_name)
            )
            for param_name in output_parameter_keys
        },
        artifacts={
            artifact_name: artifact_type_schema_to_artifact_list(
                name=artifact_name,
                artifact_type=artifact_spec.artifact_type,
                task_root=task_root,
            )
            for artifact_name, artifact_spec in component_spec.output_definitions.artifacts.items()
        },
        output_file=os.path.join(task_root, _EXECUTOR_OUTPUT_FILE),
    )
    return pipeline_spec_pb2.ExecutorInput(
        inputs=inputs,
        outputs=outputs,
    )


def _input_parameter_values(
    parameter_names: List[str],
    arguments: Dict[str, Any],
    definitions: Mapping[
        str, pipeline_spec_pb2.ComponentInputsSpec.ParameterSpec
    ],
) -> Dict[str, struct_pb2.Value]:
    """Returns the executor input values of the named parameters.

    Like the backend, a parameter without a value takes its default and
    is left out without one, so the component uses its own default.
    """
    parameter_values = {}
    for name in parameter_names:
        value = arguments.get(name)
        if value is not None:
            parameter_values[name] = pipeline_spec_builder.to_protobuf_value(
                value
            )
        elif name in definitions and definitions[name].HasField(
            'default_value'
        ):
            parameter_values[name] = definitions[name].default_value
    return parameter_values


def get_local_pipeline_resource_name(pipeline_name: str) -> str:
    """Gets the local pipeline resource name from the pipeline name in
    PipelineSpec.

    Args:
        pipeline_name: The pipeline name provided by PipelineSpec.pipelineInfo.name.

    Returns:
        The local pipeline resource name. Includes timestamp.
    """
    timestamp = datetime.datetime.now().strftime('%Y-%m-%d-%H-%M-%S-%f')
    return f'{pipeline_name}-{timestamp}'


def get_local_task_resource_name(component_name: str) -> str:
    """Gets the local task resource name from the component name in
    PipelineSpec.

    Args:
        component_name: The component name provided as the key for the component's ComponentSpec
    message. Takes the form comp-*.

    Returns:
        The local task resource name.
    """
    return component_name[len(utils.COMPONENT_NAME_PREFIX) :]


def construct_local_task_root(
    pipeline_root: str,
    pipeline_resource_name: str,
    task_resource_name: str,
) -> str:
    """Constructs the local task root directory for a task."""
    return os.path.join(
        pipeline_root,
        pipeline_resource_name,
        task_resource_name,
    )


def artifact_type_schema_to_artifact_list(
    name: str,
    artifact_type: pipeline_spec_pb2.ArtifactTypeSchema,
    task_root: str,
) -> pipeline_spec_pb2.ArtifactList:
    """Constructs an ArtifactList instance for an artifact in ExecutorInput."""
    return pipeline_spec_pb2.ArtifactList(
        artifacts=[
            pipeline_spec_pb2.RuntimeArtifact(
                name=name,
                type=artifact_type,
                uri=os.path.join(task_root, name),
                # metadata always starts empty for output artifacts
                metadata=struct_pb2.Struct(),
            )
        ]
    )


def dict_to_protobuf_struct(d: Dict[str, Any]) -> struct_pb2.Struct:
    """Converts a Python dictionary to a prototobuf Struct."""
    protobuf_struct = struct_pb2.Struct()
    protobuf_struct.update(d)
    return protobuf_struct


def dsl_artifact_to_artifact_list(
    artifact: Union[dsl.Artifact, List[dsl.Artifact]],
) -> pipeline_spec_pb2.ArtifactList:
    """Converts a dsl.Artifact (or list of them) to a protobuf ArtifactList.

    A list is produced when the consumer's input came from
    `dsl.Collected` over a ParallelFor fan-out.
    """
    artifacts = artifact if isinstance(artifact, list) else [artifact]
    return pipeline_spec_pb2.ArtifactList(
        artifacts=[
            pipeline_spec_pb2.RuntimeArtifact(
                name=a.name,
                type=pipeline_spec_pb2.ArtifactTypeSchema(
                    schema_title=a.schema_title, schema_version=a.schema_version
                ),
                uri=a.uri,
                metadata=dict_to_protobuf_struct(a.metadata),
            )
            for a in artifacts
        ]
    )


def executor_input_to_dict(
    executor_input: pipeline_spec_pb2.ExecutorInput,
    component_spec: pipeline_spec_pb2.ComponentSpec,
) -> Dict[str, Any]:
    """Converts the executor input to a dictionary.

    Since protobuf value represents ints and floats the same way, we
    cast ints to their correct type, including whole numbers nested in
    LIST, STRUCT and PipelineTaskFinalStatus parameters. This should be
    called before replacing placeholders with values.

    This is consistent with the remote backend behavior.
    """
    executor_input_dict = json_format.MessageToDict(executor_input)
    parameter_types = {
        in_param_name: parameter_spec.parameter_type
        for in_param_name, parameter_spec in component_spec.input_definitions.parameters.items()
    }
    parameter_values = executor_input_dict.get('inputs', {}).get(
        'parameterValues', {}
    )
    for param_name, param_value in parameter_values.items():
        parameter_type = parameter_types.get(param_name)
        if (
            parameter_type
            == pipeline_spec_pb2.ParameterType.ParameterTypeEnum.NUMBER_INTEGER
        ):
            parameter_values[param_name] = int(param_value)
        elif parameter_type in executor_output_utils.NESTED_PARAMETER_TYPES:
            parameter_values[param_name] = (
                executor_output_utils.cast_nested_whole_numbers(param_value)
            )
    return executor_input_dict
