# Copyright 2022 The Kubeflow Authors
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
"""Pipeline as a component (aka graph component)."""

import inspect
import uuid
from typing import Any, Callable, List, Optional

from kfp import dsl
from kfp.compiler import pipeline_spec_builder as builder
from kfp.dsl import (
    base_component,
    pipeline_channel,
    pipeline_config,
    pipeline_context,
    pipeline_task,
    structures,
    tasks_group,
)
from kfp.pipeline_spec import pipeline_spec_pb2


def _is_workspace_path_character(character: str) -> bool:
    """Whether character can be part of a workspace path.

    This mirrors isPathCharacter in the backend driver and the
    WORKSPACE_MOUNT_PATH_PATTERN character classes: ASCII letters and
    digits plus ``/._-~``. Anything else, including a non-ASCII
    character, ends the path.
    """
    return (
        'a' <= character <= 'z'
        or 'A' <= character <= 'Z'
        or '0' <= character <= '9'
        or character in '/._-~'
    )


def _has_workspace_path_boundary(text: str, prefix: str) -> bool:
    """Whether text holds prefix at a directory boundary.

    The character after the prefix must be a path separator, the end of
    the text, or a character that cannot be part of a path. A longer
    directory name such as
    file:///kfp-workspace-backup/x
    does not count.
    """
    start = 0
    while True:
        found = text.find(prefix, start)
        if found < 0:
            return False
        end = found + len(prefix)
        if (
            end == len(text)
            or text[end] == '/'
            or not _is_workspace_path_character(text[end])
        ):
            return True
        start = found + 1


def _refers_to_workspace(value: Any, _is_top_level: bool = True) -> bool:
    """Reports whether a task input value refers to the workspace.

    Args:
        value: A task input value. Lists and dicts, such as static
            collections, refer to the workspace when any of their values do.
        _is_top_level: Whether value itself is the task input, rather than a
            member of a list or dict parameter. The backend driver mounts the
            workspace for a plain string input that contains the workspace
            mount path anywhere, such as a file URI or a compact flag
            argument, so the top-level check matches that. Members of a list
            or dict keep the stricter path-of-its-own check, plus the file
            URI and compact flag forms that the driver mounts for.

    Returns:
        True if a string in value contains the workspace path placeholder
        or a path under the workspace mount path, False otherwise.
    """
    if isinstance(value, str):
        if dsl.WORKSPACE_PATH_PLACEHOLDER in value:
            return True
        mount_path = dsl.constants.WORKSPACE_MOUNT_PATH
        if _is_top_level:
            return mount_path in value
        return (
            dsl.constants.WORKSPACE_MOUNT_PATH_PATTERN.search(value) is not None
            or _has_workspace_path_boundary(value, 'file://' + mount_path)
            or _has_workspace_path_boundary(value, '-o' + mount_path)
        )
    if isinstance(value, (list, tuple)):
        return any(
            _refers_to_workspace(item, _is_top_level=False) for item in value
        )
    if isinstance(value, dict):
        return any(
            _refers_to_workspace(item, _is_top_level=False)
            for item in value.values()
        )
    return False


class GraphComponent(base_component.BaseComponent):
    """A component defined via @dsl.pipeline decorator.

    Attribute:
        pipeline_func: The function that becomes the implementation of this component.
    """

    def __init__(
        self,
        component_spec: structures.ComponentSpec,
        pipeline_func: Callable,
        display_name: Optional[str] = None,
        pipeline_config: pipeline_config.PipelineConfig = None,
    ):
        super().__init__(component_spec=component_spec)
        self.pipeline_func = pipeline_func
        self.pipeline_config = pipeline_config

        args_list = []
        signature = inspect.signature(pipeline_func)

        for arg_name in signature.parameters:
            input_spec = component_spec.inputs[arg_name]
            args_list.append(
                pipeline_channel.create_pipeline_channel(
                    name=arg_name,
                    channel_type=input_spec.type,
                    is_artifact_list=input_spec.is_artifact_list,
                )
            )

        with pipeline_context.Pipeline(
            self.component_spec.name
        ) as dsl_pipeline:
            pipeline_outputs = pipeline_func(*args_list)

        if not dsl_pipeline.tasks:
            raise ValueError('Task is missing from pipeline.')

        # Validate workspace configuration if workspace features are used
        self._validate_workspace_requirements(dsl_pipeline, pipeline_config)

        # Making the pipeline group name unique to prevent name clashes with
        # templates
        pipeline_group = dsl_pipeline.groups[0]
        pipeline_group.name = uuid.uuid4().hex

        pipeline_spec, platform_spec = builder.create_pipeline_spec(
            pipeline=dsl_pipeline,
            component_spec=self.component_spec,
            pipeline_outputs=pipeline_outputs,
            pipeline_config=pipeline_config,
        )

        pipeline_root = getattr(pipeline_func, 'pipeline_root', None)
        if pipeline_root is not None:
            pipeline_spec.default_pipeline_root = pipeline_root
        if display_name is not None:
            pipeline_spec.pipeline_info.display_name = display_name
        if component_spec.description is not None:
            pipeline_spec.pipeline_info.description = component_spec.description

        self.component_spec.implementation.graph = pipeline_spec
        self.component_spec.platform_spec = platform_spec

    def _is_nullable_pipeline_input(self, value: Any) -> bool:
        """Returns whether value is an input of this pipeline that is null when
        the caller doesn't set it."""
        if (
            not isinstance(value, pipeline_channel.PipelineParameterChannel)
            or value.task_name is not None
        ):
            return False
        input_spec = (self.component_spec.inputs or {}).get(value.name)
        return (
            input_spec is not None
            and input_spec.optional
            and input_spec.default is None
        )

    def _detect_workspace_usage_in_tasks(
        self, tasks: List[pipeline_task.PipelineTask]
    ) -> bool:
        """Detects if any task in the list uses workspace features.

        Args:
            tasks: List of pipeline tasks to check for workspace usage.

        Returns:
            True if any task uses workspace features, False otherwise.
        """

        for task in tasks:
            if hasattr(task, 'inputs') and task.inputs:
                for input_value in task.inputs.values():
                    if _refers_to_workspace(input_value):
                        return True

            # An input that the task doesn't set, or binds to an unset
            # optional pipeline input, takes its default value.
            for input_name, input_spec in (
                task.component_spec.inputs or {}
            ).items():
                if (
                    input_name not in task.inputs
                    or self._is_nullable_pipeline_input(task.inputs[input_name])
                ) and _refers_to_workspace(input_spec.default):
                    return True

        return False

    def _detect_workspace_usage_in_groups(
        self, groups: List[tasks_group.TasksGroup]
    ) -> bool:
        """Detects if any task group uses workspace features.

        Args:
            groups: List of task groups to check for workspace usage.

        Returns:
            True if any task uses workspace features, False otherwise.
        """
        for group in groups:
            # Check tasks in the current group
            if hasattr(group, 'tasks') and group.tasks:
                if self._detect_workspace_usage_in_tasks(group.tasks):
                    return True

            # Recursively check nested groups
            if hasattr(group, 'groups') and group.groups:
                if self._detect_workspace_usage_in_groups(group.groups):
                    return True

        return False

    def _validate_workspace_requirements(
        self,
        pipeline: pipeline_context.Pipeline,
        pipeline_config: Optional[pipeline_config.PipelineConfig],
    ) -> None:
        """Validates that workspace is configured if workspace features are
        used in the pipeline.

        Args:
            pipeline: The pipeline instance to validate.
            pipeline_config: The pipeline configuration.

        Raises:
            ValueError: If workspace features are used but workspace is not configured in PipelineConfig.
        """

        workspace_used = False

        if pipeline.groups:
            workspace_used = self._detect_workspace_usage_in_groups(
                pipeline.groups
            )

        # If workspace features are used, ensure workspace is configured
        if workspace_used:
            if (
                pipeline_config is None
                or pipeline_config.workspace is None
                or not getattr(pipeline_config.workspace, 'size', None)
            ):
                raise ValueError(
                    'Workspace features are used (e.g., dsl.WORKSPACE_PATH_PLACEHOLDER) but PipelineConfig.workspace.size is not set.'
                )

    @property
    def pipeline_spec(self) -> pipeline_spec_pb2.PipelineSpec:
        """Returns the pipeline spec of the component."""
        return self.component_spec.implementation.graph

    def execute(self, **kwargs):
        raise RuntimeError('Graph component has no local execution mode.')
