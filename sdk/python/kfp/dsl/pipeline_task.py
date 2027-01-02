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
"""Pipeline task class and operations."""

import copy
import enum
import functools
import inspect
import itertools
import re
import warnings
from typing import TYPE_CHECKING, Any, Dict, List, Mapping, Optional, Union

from kfp.dsl import for_loop, pipeline_channel, placeholders, structures, utils
from kfp.dsl.types import type_utils
from kfp.local import pipeline_orchestrator
from kfp.pipeline_spec import pipeline_spec_pb2

_register_task_handler = lambda task: utils.maybe_rename_for_k8s(
    task.component_spec.name
)

if TYPE_CHECKING:
    from kfp.dsl import tasks_group

AfterDependencyType = Union['PipelineTask', 'tasks_group.ExitHandler']


class TaskState(enum.Enum):
    FUTURE = 'FUTURE'
    FINAL = 'FINAL'


class ListBinding(enum.Enum):
    """How a Python list argument binds to a component input."""

    NONE = 'none'
    """The argument is not a list containing pipeline channels."""
    STATIC = 'static'
    """The list compiles to a static parameter or artifact list."""
    LEGACY = 'legacy'
    """The list compiles to a constant containing channel placeholders."""


def _list_item_type(input_spec: structures.InputSpec) -> Optional[str]:
    """Returns the element annotation of a ``List[T]`` input, if any."""
    return for_loop._get_loop_item_type(input_spec.type)


def _list_item_input_spec(
    item_type: Optional[str],
) -> Optional[structures.InputSpec]:
    """Returns the spec of a mapped ``List[T]`` element type.

    Returns None for an untyped list, which accepts any scalar item.
    """
    if item_type is None:
        return None
    return structures.InputSpec(
        type=type_utils.IR_TYPE_TO_IN_MEMORY_SPEC_TYPE[
            type_utils.get_parameter_type_name(item_type)
        ]
    )


def _may_hold_collection(
    member: pipeline_channel.PipelineParameterChannel,
) -> bool:
    """Returns whether member is a loop item, or a field of one, that may hold
    a list, a struct or null although its type is scalar.

    An item of an untyped list is typed ``String`` whatever it holds, an
    item of a raw list is typed after the list's first element, and a field
    of a raw record is typed after the first field of the first record.
    """
    if isinstance(member, for_loop.LoopArgumentVariable):
        records = member.items_or_pipeline_channel
        return isinstance(records, list) and any(
            not isinstance(record, dict)
            or record.get(member.subvar_name) is None
            or isinstance(record[member.subvar_name], (list, dict))
            for record in records
        )
    if not isinstance(member, for_loop.LoopParameterArgument):
        return False
    items = member.items_or_pipeline_channel
    if isinstance(items, list):
        return any(type(item) is not type(items[0]) for item in items)
    return for_loop._get_loop_item_type(items.channel_type) is None


def _has_guessed_type(
    member: pipeline_channel.PipelineParameterChannel,
) -> bool:
    """Returns whether member is a field of a loop item without a declared
    type, such as a field of a raw record or of an untyped dict."""
    if not isinstance(member, for_loop.LoopArgumentVariable):
        return False
    if isinstance(member.items_or_pipeline_channel, list):
        return True
    declared_type = for_loop._get_subvar_type(member.loop_argument.channel_type)
    return (
        declared_type is None
        or type_utils.get_parameter_type(declared_type) is None
    )


def _is_static_parameter_member(
    member: Any,
    item_spec: Optional[structures.InputSpec],
) -> bool:
    """Returns whether a member can be a static parameter list item.

    A static item is either a scalar parameter channel compatible with
    the list element type or an ordinary value containing no channels.
    ``None`` is not a static item, since the backend rejects null items.
    A loop item that may hold a list or a struct is never a static item. A
    field of a loop item whose type is guessed is a static item only for an
    untyped list, because its compatibility with the element type cannot be
    checked.
    """
    if not isinstance(member, pipeline_channel.PipelineChannel):
        return (
            member is not None
            and not pipeline_channel.extract_pipeline_channels_from_any(member)
        )
    if not isinstance(member, pipeline_channel.PipelineParameterChannel):
        return False
    if type_utils.get_parameter_type(member.channel_type) in (
        type_utils.LIST,
        type_utils.STRUCT,
    ):
        return False
    if _may_hold_collection(member):
        return False
    if item_spec is None:
        return True
    if _has_guessed_type(member):
        return False
    try:
        type_utils.verify_type_compatibility(
            given_value=member,
            expected_spec=item_spec,
            error_message_prefix='',
        )
    except type_utils.InconsistentTypeException:
        return False
    return True


def _validate_static_artifact_list(
    members: List[Any],
    input_spec: structures.InputSpec,
    error_message_prefix: str,
) -> None:
    """Validates a list bound to an ``Input[List[Artifact]]`` input."""
    scalar_input_spec = structures.InputSpec(type=input_spec.type)
    for index, member in enumerate(members):
        if not isinstance(member, pipeline_channel.PipelineArtifactChannel):
            raise TypeError(
                f'{error_message_prefix}Artifact list item {index} must be a '
                f'scalar artifact channel, got {type(member).__name__}.'
            )
        if member.is_artifact_list:
            raise TypeError(
                f'{error_message_prefix}Artifact list item {index} must be scalar.'
            )
        type_utils.verify_type_compatibility(
            given_value=member,
            expected_spec=scalar_input_spec,
            error_message_prefix=error_message_prefix,
        )


def classify_list_argument(
    argument_value: Any,
    input_spec: structures.InputSpec,
    error_message_prefix: str = '',
) -> ListBinding:
    """Classifies how a list argument containing channels is compiled.

    Lists bound to artifact-list inputs must be static artifact lists. Lists
    bound to ``List`` parameter inputs are static when every member is a
    compatible scalar parameter channel or a channel-free value; any other
    list containing channels, including lists bound to element types with no
    parameter mapping such as ``Any``, keeps the placeholder lowering that
    predates static lists, so existing pipelines continue to compile.

    Returns:
        The binding for the argument.

    Raises:
        TypeError: If the list contains ``dsl.OneOf`` members or is an
            invalid artifact list.
    """
    if not isinstance(
        argument_value, list
    ) or not pipeline_channel.extract_pipeline_channels_from_any(
        argument_value
    ):
        return ListBinding.NONE

    for index, member in enumerate(argument_value):
        if isinstance(member, pipeline_channel.OneOfMixin):
            raise TypeError(
                f'{error_message_prefix}List item {index} cannot be dsl.OneOf.'
            )

    if input_spec.is_artifact_list:
        _validate_static_artifact_list(
            members=argument_value,
            input_spec=input_spec,
            error_message_prefix=error_message_prefix,
        )
        return ListBinding.STATIC

    if (
        not type_utils.is_parameter_type(input_spec.type)
        or type_utils.get_parameter_type(input_spec.type) != type_utils.LIST
    ):
        return ListBinding.NONE

    item_type = _list_item_type(input_spec)
    # Element annotations such as Any, Optional[str] or Literal[...] have no
    # parameter type, so member compatibility cannot be checked statically.
    if (
        item_type is not None
        and type_utils.get_parameter_type(item_type) is None
    ):
        return ListBinding.LEGACY
    item_spec = _list_item_input_spec(item_type)
    has_channel_member = any(
        isinstance(member, pipeline_channel.PipelineChannel)
        for member in argument_value
    )
    # Check a repeated member once, since checking a loop item reads every item
    # of its loop.
    unique_members = {id(member): member for member in argument_value}.values()
    if has_channel_member and all(
        _is_static_parameter_member(member, item_spec)
        for member in unique_members
    ):
        return ListBinding.STATIC
    return ListBinding.LEGACY


def _upstream_output_task_name(
    channel: pipeline_channel.PipelineChannel,
) -> Optional[str]:
    """Returns the upstream task whose output the static list member is, or
    None for a pipeline input or a loop item.

    A loop item carries the name of the task that produced the items it
    iterates over, but it is an input of each iteration, which has its
    item even when an upstream task of the consumer fails.
    """
    if isinstance(
        channel,
        (
            for_loop.LoopParameterArgument,
            for_loop.LoopArtifactArgument,
            for_loop.LoopArgumentVariable,
        ),
    ):
        return None
    return channel.task_name


def _static_list_upstream_task_name(
    argument_value: Any,
    input_spec: structures.InputSpec,
) -> Optional[str]:
    """Returns the first upstream task whose output a static list argument
    contains, or None.

    Lists compiled as constants with placeholders are not static lists.
    """
    if classify_list_argument(argument_value, input_spec) != ListBinding.STATIC:
        return None
    for member in argument_value:
        if isinstance(member, pipeline_channel.PipelineChannel):
            upstream_task_name = _upstream_output_task_name(member)
            if upstream_task_name is not None:
                return upstream_task_name
    return None


def _validate_static_value(value: Any, method_name: str) -> None:
    """Rejects pipeline channels where only a static value is supported.

    Args:
        value: The value passed to the task setter.
        method_name: Name of the setter, used in the error message.

    Raises:
        ValueError: If value is a pipeline channel or a string with an
            embedded channel reference.
    """
    if isinstance(
        value, pipeline_channel.PipelineChannel
    ) or pipeline_channel.extract_pipeline_channels_from_any(value):
        raise ValueError(
            f'{method_name} only supports static values, but the value '
            'references a pipeline parameter, loop item or task output. '
            'Pass dynamic values to the component as inputs instead.'
        )


def block_if_final(custom_message: Optional[str] = None):

    def actual_decorator(method):
        method_name = method.__name__

        @functools.wraps(method)
        def wrapper(self: 'PipelineTask', *args, **kwargs):
            if self.state == TaskState.FINAL:
                raise Exception(
                    custom_message
                    or f"Task configuration methods are not supported for local execution. Got call to '.{method_name}()'."
                )
            elif self.state == TaskState.FUTURE:
                return method(self, *args, **kwargs)
            else:
                raise ValueError(
                    f'Got unknown {TaskState.__name__}: {self.state}.'
                )

        return wrapper

    return actual_decorator


def warn_if_final():
    """Decorator for K8s-only task config methods that have no local
    equivalent.

    In local execution (FINAL state), emits a warning and returns self
    instead of raising.
    """

    def actual_decorator(method):
        method_name = method.__name__

        @functools.wraps(method)
        def wrapper(self: 'PipelineTask', *args, **kwargs):
            if self.state == TaskState.FINAL:
                import warnings

                warnings.warn(
                    f"'.{method_name}()' is not used by the current local runner and will be ignored.",
                    stacklevel=2,
                )
                return self
            elif self.state == TaskState.FUTURE:
                return method(self, *args, **kwargs)
            else:
                raise ValueError(
                    f'Got unknown {TaskState.__name__}: {self.state}.'
                )

        return wrapper

    return actual_decorator


class PipelineTask:
    """Represents a pipeline task (instantiated component).

    **Note:** ``PipelineTask`` should not be constructed by pipeline authors directly, but instead obtained via an instantiated component (see example).

    Holds operations available on a task object, such as
    ``.after()``, ``.set_memory_limit()``, ``.enable_caching()``, etc.

    Args:
        component_spec: The component definition.
        args: The dictionary of arguments on which the component was called to instantiate this task.

    Example:
      ::

        @dsl.component
        def identity(message: str) -> str:
            return message

        @dsl.pipeline(name='my_pipeline')
        def my_pipeline():
            # task is an instance of PipelineTask
            task = identity(message='my string')
    """

    _register_task_handler = _register_task_handler

    # Fallback behavior for compiling a component. This should be overridden by
    # pipeline `register_task_and_generate_id` if compiling a pipeline (more
    # than one component).

    def __init__(
        self,
        component_spec: structures.ComponentSpec,
        args: Dict[str, Any],
        execute_locally: bool = False,
        execution_caching_default: bool = True,
        execution_cache_key: Optional[str] = None,
    ) -> None:
        """Initializes a PipelineTask instance."""
        # import within __init__ to avoid circular import
        from kfp.dsl.tasks_group import TasksGroup

        self.state = TaskState.FUTURE
        self.parent_task_group: Union[None, TasksGroup] = None
        args = args or {}

        for input_name, argument_value in args.items():
            if input_name not in component_spec.inputs:
                raise ValueError(
                    f'Component {component_spec.name!r} got an unexpected input:'
                    f' {input_name!r}.'
                )

            input_spec = component_spec.inputs[input_name]

            error_message_prefix = (
                f'Incompatible argument passed to the input '
                f'{input_name!r} of component {component_spec.name!r}: '
            )
            list_binding = classify_list_argument(
                argument_value=argument_value,
                input_spec=input_spec,
                error_message_prefix=error_message_prefix,
            )
            if list_binding == ListBinding.LEGACY:
                warnings.warn(
                    f'The list passed to input {input_name!r} of component '
                    f'{component_spec.name!r} is compiled as a constant with '
                    'pipeline channel placeholders, so its items are passed as '
                    'untyped strings. To bind typed values, pass a list whose '
                    'items are scalar task outputs, pipeline inputs or loop '
                    'items of a known type compatible with the list element '
                    'type, or ordinary values other than None.',
                    stacklevel=2,
                )
            if list_binding != ListBinding.STATIC:
                type_utils.verify_type_compatibility(
                    given_value=argument_value,
                    expected_spec=input_spec,
                    error_message_prefix=error_message_prefix,
                )

        self.component_spec = component_spec

        self._task_spec = structures.TaskSpec(
            name=self._register_task_handler(),
            inputs=dict(args.items()),
            dependent_tasks=[],
            component_ref=component_spec.name,
            enable_caching=execution_caching_default,
            cache_key=execution_cache_key,
        )
        self._run_after: List[str] = []

        self.importer_spec = None
        self.container_spec = None
        self.pipeline_spec = None
        self._ignore_upstream_failure_tag = False
        # platform_config for this primitive task; empty if task is for a graph component
        self.platform_config = {}

        def validate_placeholder_types(
            component_spec: structures.ComponentSpec,
        ) -> None:
            inputs_dict = component_spec.inputs or {}
            outputs_dict = component_spec.outputs or {}
            for arg in itertools.chain(
                (component_spec.implementation.container.command or []),
                (component_spec.implementation.container.args or []),
            ):
                check_primitive_placeholder_is_used_for_correct_io_type(
                    inputs_dict, outputs_dict, arg
                )

        if component_spec.implementation.container is not None:
            validate_placeholder_types(component_spec)
            self.container_spec = (
                self._extract_container_spec_and_convert_placeholders(
                    component_spec=component_spec
                )
            )
        elif component_spec.implementation.importer is not None:
            self.importer_spec = component_spec.implementation.importer
            self.importer_spec.artifact_uri = args['uri']
        else:
            self.pipeline_spec = self.component_spec.implementation.graph

        self._outputs = {
            output_name: pipeline_channel.create_pipeline_channel(
                name=output_name,
                channel_type=output_spec.type,
                task_name=self._task_spec.name,
                is_artifact_list=output_spec.is_artifact_list,
            )
            for output_name, output_spec in (
                component_spec.outputs or {}
            ).items()
        }

        self._inputs = args

        self._channel_inputs = [
            value
            for _, value in args.items()
            if isinstance(value, pipeline_channel.PipelineChannel)
        ] + pipeline_channel.extract_pipeline_channels_from_any(
            [
                value
                for _, value in args.items()
                if not isinstance(value, pipeline_channel.PipelineChannel)
            ]
        )

        if execute_locally:
            self._execute_locally(args=args)

    def _execute_locally(self, args: Dict[str, Any]) -> None:
        """Execute the pipeline task locally.

        Set the task state to FINAL and update the outputs.
        """
        from kfp.local import task_dispatcher

        if self.pipeline_spec is not None:
            self._outputs = pipeline_orchestrator.run_local_pipeline(
                pipeline_spec=self.pipeline_spec,
                arguments=args,
            )
        elif self.component_spec is not None:
            self._outputs = task_dispatcher.run_single_task(
                pipeline_spec=self.component_spec.to_pipeline_spec(),
                arguments=args,
            )
        else:
            # user should never hit this
            raise ValueError(
                'One of pipeline_spec or component_spec must not be None for local execution.'
            )
        self.state = TaskState.FINAL

    @property
    @block_if_final(
        'Platform-specific features are not supported for local execution.'
    )
    def platform_spec(self) -> pipeline_spec_pb2.PlatformSpec:
        """PlatformSpec for all tasks in the pipeline as task.

        Only for use on tasks created from GraphComponents.
        """
        if self.pipeline_spec:
            return self.component_spec.platform_spec

        # can only create primitive task platform spec at compile-time, since the executor label is not known until then
        pipeline_property = '.platform_spec'
        primitive_property = '.platform_config'
        raise ValueError(
            f'Can only access {pipeline_property!r} property on tasks '
            f'created from pipelines. Use {primitive_property!r} for tasks '
            f'created from primitive components.'
        )

    @property
    def name(self) -> str:
        """The name of the task.

        Unique within its parent group.
        """
        return self._task_spec.name

    @property
    def inputs(
        self,
    ) -> Dict[
        str, Union[type_utils.PARAMETER_TYPES, pipeline_channel.PipelineChannel]
    ]:
        """The inputs passed to the task."""
        return self._inputs

    @property
    def channel_inputs(self) -> List[pipeline_channel.PipelineChannel]:
        """The list of all channel inputs passed to the task.

        :meta private:
        """
        return self._channel_inputs

    @property
    def output(self) -> pipeline_channel.PipelineChannel:
        """The single output of the task.

        Used when a task has exactly one output parameter.
        """
        if len(self._outputs) != 1:
            raise AttributeError(
                'The task has multiple outputs. Please reference the output by its name.'
            )
        return list(self._outputs.values())[0]

    @property
    def outputs(self) -> Mapping[str, pipeline_channel.PipelineChannel]:
        """The dictionary of outputs of the task.

        Used when a task has more the one output or uses an
        ``OutputPath`` or ``Output[Artifact]`` type annotation.
        """
        return self._outputs

    @property
    @block_if_final(
        'Task has no dependent tasks since it is executed independently.'
    )
    def dependent_tasks(self) -> List[str]:
        """A list of the dependent task names."""
        return self._task_spec.dependent_tasks

    def _extract_container_spec_and_convert_placeholders(
        self, component_spec: structures.ComponentSpec
    ) -> structures.ContainerSpecImplementation:
        """Extracts a ContainerSpec from a ComponentSpec and converts
        placeholder objects to strings.

        Args:
            component_spec: The component definition.
        """
        container_spec = copy.deepcopy(component_spec.implementation.container)
        if container_spec is None:
            raise ValueError(
                '_extract_container_spec_and_convert_placeholders used incorrectly. ComponentSpec.implementation.container is None.'
            )
        container_spec.command = [
            placeholders.convert_command_line_element_to_string(e)
            for e in container_spec.command or []
        ]
        container_spec.args = [
            placeholders.convert_command_line_element_to_string(e)
            for e in container_spec.args or []
        ]
        return container_spec

    def register_pipeline_channels(
        self, pipeline_channels: List[pipeline_channel.PipelineChannel]
    ) -> None:
        """Registers additional pipeline channels consumed by the task.

        Args:
            pipeline_channels: Pipeline channels to add to the task's tracked
                inputs.

        Channels are deduplicated by their serialized ``pattern`` so the same
        runtime reference is only registered once.
        """
        existing_channel_patterns = {
            channel.pattern for channel in self._channel_inputs
        }
        for channel in pipeline_channels:
            if channel.pattern not in existing_channel_patterns:
                self._channel_inputs.append(channel)
                existing_channel_patterns.add(channel.pattern)

    def _register_pipeline_channels(
        self, pipeline_channels: List[pipeline_channel.PipelineChannel]
    ) -> None:
        """Backwards-compatible wrapper for ``register_pipeline_channels``."""
        self.register_pipeline_channels(pipeline_channels)

    @block_if_final()
    def set_caching_options(
        self, enable_caching: bool, cache_key: Optional[str] = None
    ) -> 'PipelineTask':
        """Sets caching options for the task.

        Args:
            enable_caching: Whether to enable caching.
            cache_key: Customized cache key for this task. The customized cache
                key is combined with component reference identity to prevent
                cross-component cache collisions. When a custom cache key is
                provided, all automatic inputs, base image, command, arguments,
                and PVC names are ignored during cache key generation. Default
                None.

        Returns:
            Self return to allow chained setting calls.
        """
        self._task_spec.enable_caching = enable_caching
        self._task_spec.cache_key = cache_key
        return self

    def _ensure_container_spec_exists(self) -> None:
        """Ensures that the task has a container spec."""
        caller_method_name = inspect.stack()[1][3]

        if self.container_spec is None:
            raise ValueError(
                f'{caller_method_name} can only be used on single-step components, not pipelines used as components, or special components like importers.'
            )

    def _validate_cpu_request_limit(self, cpu: str) -> str:
        """Validates cpu request/limit string and converts to its numeric
        string value.

        Args:
            cpu: CPU requests or limits. This string should be a number or a
                number followed by an "m" to indicate millicores (1/1000). For
                more information, see `Specify a CPU Request and a CPU Limit
                <https://kubernetes.io/docs/tasks/configure-pod-container/assign-cpu-resource/#specify-a-cpu-request-and-a-cpu-limit>`_.

        Raises:
            ValueError if the cpu request/limit string value is invalid.

        Returns:
            The numeric string of the cpu request/limit.
        """
        if isinstance(cpu, pipeline_channel.PipelineChannel):
            cpu = str(cpu)
        else:
            if re.match(r'([0-9]*[.])?[0-9]+m?$', cpu) is None:
                raise ValueError(
                    'Invalid cpu string. Should be float or integer, or integer'
                    ' followed by "m".'
                )
        return cpu

    @warn_if_final()
    def set_cpu_request(
        self, cpu: Union[str, pipeline_channel.PipelineChannel]
    ) -> 'PipelineTask':
        """Sets CPU request (minimum) for the task.

        Args:
            cpu: Minimum CPU requests required. This string should be a number
                or a number followed by an "m" to indicate millicores (1/1000).
                For more information, see `Specify a CPU Request and a CPU Limit
                <https://kubernetes.io/docs/tasks/configure-pod-container/assign-cpu-resource/#specify-a-cpu-request-and-a-cpu-limit>`_.

        Returns:
            Self return to allow chained setting calls.
        """
        self._ensure_container_spec_exists()

        cpu = self._validate_cpu_request_limit(cpu)

        if self.container_spec.resources is not None:
            self.container_spec.resources.cpu_request = cpu
        else:
            self.container_spec.resources = structures.ResourceSpec(
                cpu_request=cpu
            )

        return self

    @warn_if_final()
    def set_cpu_limit(
        self, cpu: Union[str, pipeline_channel.PipelineChannel]
    ) -> 'PipelineTask':
        """Sets CPU limit (maximum) for the task.

        Args:
            cpu: Maximum CPU requests allowed. This string should be a number
                or a number followed by an "m" to indicate millicores (1/1000).
                For more information, see `Specify a CPU Request and a CPU Limit
                <https://kubernetes.io/docs/tasks/configure-pod-container/assign-cpu-resource/#specify-a-cpu-request-and-a-cpu-limit>`_.

        Returns:
            Self return to allow chained setting calls.
        """
        self._ensure_container_spec_exists()

        cpu = self._validate_cpu_request_limit(cpu)

        if self.container_spec.resources is not None:
            self.container_spec.resources.cpu_limit = cpu
        else:
            self.container_spec.resources = structures.ResourceSpec(
                cpu_limit=cpu
            )

        return self

    @warn_if_final()
    def set_accelerator_limit(
        self, limit: Union[int, str, pipeline_channel.PipelineChannel]
    ) -> 'PipelineTask':
        """Sets accelerator limit (maximum) for the task. Only applies if
        accelerator type is also set via .set_accelerator_type().

        Args:
            limit: Maximum number of accelerators allowed. Must be a
                non-negative integer, a string of ASCII digits (0-9), or a
                pipeline parameter or task output. None is not accepted.

        Returns:
            Self return to allow chained setting calls.

        Raises:
            ValueError: If limit is not one of the accepted values.
        """
        self._ensure_container_spec_exists()
        if isinstance(limit, pipeline_channel.PipelineChannel):
            limit = str(limit)
        else:
            if isinstance(limit, float):
                raise ValueError('limit must be a non-negative integer.')
            if isinstance(limit, int):
                if limit < 0:
                    raise ValueError('limit must be a non-negative integer.')
                limit = str(limit)
            if (
                not isinstance(limit, str)
                or re.fullmatch(r'[0-9]+', limit) is None
            ):
                raise ValueError('limit must be a non-negative integer.')

        if self.container_spec.resources is not None:
            self.container_spec.resources.accelerator_count = limit
        else:
            self.container_spec.resources = structures.ResourceSpec(
                accelerator_count=limit
            )

        return self

    @warn_if_final()
    def set_gpu_limit(self, gpu: str) -> 'PipelineTask':
        """Sets GPU limit (maximum) for the task. Only applies if accelerator
        type is also set via .add_accelerator_type().

        Args:
            gpu: The maximum GPU requests allowed. This string should be a positive integer number of GPUs.

        Returns:
            Self return to allow chained setting calls.

        :meta private:
        """
        warnings.warn(
            f'{self.set_gpu_limit.__name__!r} is deprecated. Please use {self.set_accelerator_limit.__name__!r} instead.',
            category=DeprecationWarning,
        )
        return self.set_accelerator_limit(gpu)

    def _validate_memory_request_limit(self, memory: str) -> str:
        """Validates a memory request/limit string.

        Args:
            memory: Memory requests or limits, as a Kubernetes quantity.

        Raises:
            ValueError if the memory request/limit string value is invalid.

        Returns:
            The memory request/limit in the form Kubernetes accepts.
        """
        if isinstance(memory, pipeline_channel.PipelineChannel):
            return str(memory)

        normalized = utils.normalize_resource_quantity(memory)
        if normalized is None:
            raise ValueError(
                f'Invalid memory string {memory!r}. Should be a non-negative '
                'Kubernetes quantity, such as "512Mi", "1.5Gi", "2G" or the '
                'plain byte count "1000".'
            )
        return normalized

    @warn_if_final()
    def set_memory_request(
        self, memory: Union[str, pipeline_channel.PipelineChannel]
    ) -> 'PipelineTask':
        """Sets memory request (minimum) for the task.

        Args:
            memory: The minimum memory requests required, as a Kubernetes
                quantity such as ``'512Mi'``, ``'1.5Gi'`` or ``'2G'``. For more
                information, see `Resource units in Kubernetes
                <https://kubernetes.io/docs/concepts/configuration/manage-resources-containers/#resource-units-in-kubernetes>`_.

        Returns:
            Self return to allow chained setting calls.
        """
        self._ensure_container_spec_exists()

        memory = self._validate_memory_request_limit(memory)

        if self.container_spec.resources is not None:
            self.container_spec.resources.memory_request = memory
        else:
            self.container_spec.resources = structures.ResourceSpec(
                memory_request=memory
            )

        return self

    @warn_if_final()
    def set_memory_limit(
        self, memory: Union[str, pipeline_channel.PipelineChannel]
    ) -> 'PipelineTask':
        """Sets memory limit (maximum) for the task.

        Args:
            memory: The maximum memory allowed, as a Kubernetes quantity such
                as ``'512Mi'``, ``'1.5Gi'`` or ``'2G'``. For more information,
                see `Resource units in Kubernetes
                <https://kubernetes.io/docs/concepts/configuration/manage-resources-containers/#resource-units-in-kubernetes>`_.

        Returns:
            Self return to allow chained setting calls.
        """
        self._ensure_container_spec_exists()

        memory = self._validate_memory_request_limit(memory)

        if self.container_spec.resources is not None:
            self.container_spec.resources.memory_limit = memory
        else:
            self.container_spec.resources = structures.ResourceSpec(
                memory_limit=memory
            )

        return self

    _VALID_RETRY_POLICIES = frozenset(structures._RETRY_POLICY_MAP)

    @block_if_final()
    def set_retry(
        self,
        num_retries: int,
        backoff_duration: Optional[str] = None,
        backoff_factor: Optional[float] = None,
        backoff_max_duration: Optional[str] = None,
        policy: Optional[str] = None,
    ) -> 'PipelineTask':
        """Sets task retry parameters.

        Args:
            num_retries : Number of times to retry on failure.
            backoff_duration: Number of seconds to wait before triggering a retry. Defaults to ``'0s'`` (immediate retry).
            backoff_factor: Exponential backoff factor applied to ``backoff_duration``. For example, if ``backoff_duration="60s"`` (60 seconds) and ``backoff_factor=2``, the first retry will happen after 60 seconds, then again after 120, 240, and so on. Defaults to ``2.0``.
            backoff_max_duration: Maximum duration during which the task will be retried. Defaults to ``'3600s'``.
            policy: Controls which failure types trigger a retry. Only supported
                when using Argo Workflows as the pipeline execution engine. One of
                ``'Always'``, ``'OnFailure'``, ``'OnError'``, or
                ``'OnTransientError'``. ``'OnFailure'`` retries container exits,
                including SIGTERM (exit code 143); ``'OnError'`` retries pods that
                report no exit code, such as deletion or node loss;
                ``'OnTransientError'`` retries either when the failure message
                matches the controller's transient-error pattern; ``'Always'``
                retries both.
                Defaults to ``None``, which omits the policy so the
                deployment's Argo configuration applies; KFP's bundled
                manifests set ``'OnError'``.

        Returns:
            Self return to allow chained setting calls.

        Raises:
            ValueError: If ``num_retries`` or ``backoff_factor`` is negative,
                or ``policy`` is invalid.
        """
        if isinstance(num_retries, (int, float)) and num_retries < 0:
            raise ValueError(
                f'num_retries must be non-negative, got {num_retries}.'
            )
        if isinstance(backoff_factor, (int, float)) and backoff_factor < 0:
            raise ValueError(
                f'backoff_factor must be non-negative, got {backoff_factor}.'
            )
        if policy is not None and policy not in self._VALID_RETRY_POLICIES:
            raise ValueError(
                f'Invalid retry policy {policy!r}. '
                f'Must be one of: {sorted(self._VALID_RETRY_POLICIES)}'
            )
        self._task_spec.retry_policy = structures.RetryPolicy(
            max_retry_count=num_retries,
            backoff_duration=backoff_duration,
            backoff_factor=backoff_factor,
            backoff_max_duration=backoff_max_duration,
            policy=policy,
        )
        return self

    @warn_if_final()
    def add_node_selector_constraint(self, accelerator: str) -> 'PipelineTask':
        """Deprecated. Use :meth:`set_accelerator_type` instead.

        Sets accelerator type to use when executing this task.

        Args:
            accelerator: The name of the accelerator, such as ``'NVIDIA_TESLA_K80'``, ``'TPU_V3'``, ``'nvidia.com/gpu'`` or ``'cloud-tpus.google.com/v3'``.

        Returns:
            Self return to allow chained setting calls.
        """
        warnings.warn(
            f'{self.add_node_selector_constraint.__name__!r} is deprecated. Please use {self.set_accelerator_type.__name__!r} instead.',
            category=DeprecationWarning,
        )
        return self.set_accelerator_type(accelerator)

    @warn_if_final()
    def set_accelerator_type(
        self, accelerator: Union[str, pipeline_channel.PipelineChannel]
    ) -> 'PipelineTask':
        """Sets accelerator type to use when executing this task.

        Args:
            accelerator: The name of the accelerator, such as ``'NVIDIA_TESLA_K80'``, ``'TPU_V3'``, ``'nvidia.com/gpu'`` or ``'cloud-tpus.google.com/v3'``.

        Returns:
            Self return to allow chained setting calls.
        """
        self._ensure_container_spec_exists()
        if isinstance(accelerator, pipeline_channel.PipelineChannel):
            accelerator = str(accelerator)

        if self.container_spec.resources is not None:
            self.container_spec.resources.accelerator_type = accelerator
            if self.container_spec.resources.accelerator_count is None:
                self.container_spec.resources.accelerator_count = '1'
        else:
            self.container_spec.resources = structures.ResourceSpec(
                accelerator_count='1', accelerator_type=accelerator
            )

        return self

    @warn_if_final()
    def set_display_name(self, name: str) -> 'PipelineTask':
        """Sets display name for the task.

        Args:
            name: Display name. Must be static: pipeline parameters, loop
                items and task outputs are not supported, including inside
                f-strings.

        Returns:
            Self return to allow chained setting calls.

        Raises:
            ValueError: If name references a pipeline channel.
        """
        _validate_static_value(name, 'set_display_name')
        self._task_spec.display_name = name
        return self

    @block_if_final()
    def set_env_variable(self, name: str, value: str) -> 'PipelineTask':
        """Sets environment variable for the task.

        Args:
            name: Environment variable name.
            value: Environment variable value. Must be static: pipeline
                parameters, loop items and task outputs are not supported,
                including inside f-strings. Pass those to the component as
                inputs instead.

        Returns:
            Self return to allow chained setting calls.

        Raises:
            ValueError: If value references a pipeline channel.
        """
        _validate_static_value(value, 'set_env_variable')
        self._ensure_container_spec_exists()

        if self.container_spec.env is not None:
            self.container_spec.env[name] = value
        else:
            self.container_spec.env = {name: value}
        return self

    @block_if_final()
    def set_debug_pause(
        self,
        before: bool = False,
        after: bool = False,
        on_error: bool = False,
    ) -> 'PipelineTask':
        """Enable interactive debug-pause for the pipeline task.

        Keeps the pod alive so you can ``kubectl exec`` into it
        interactively, and lets you resume the task from the KFP UI.

        When enabled, the KFP launcher (not Argo's executor) detects the
        corresponding ``KFP_DEBUG_PAUSE_*`` environment variable and parks
        the task at the requested barrier, reporting its paused status to
        the KFP API server so it can be resumed from the UI.

        Args:
            before: If ``True``, pause before the main process starts.
                Useful for inspecting the environment, installing tools, or
                modifying inputs before execution.
            after: If ``True``, pause after the main process completes.
                Modified by ``on_error``.
            on_error: If ``True``, only pause after execution when the
                component fails (sets ``KFP_DEBUG_PAUSE_ON_ERROR`` instead
                of ``KFP_DEBUG_PAUSE_AFTER``).

        How long a task may stay paused is bounded by the
        ``KFP_DEBUG_PAUSE_MAX_DURATION`` environment variable - a Go
        duration string such as ``'30m'`` or ``'2h'``, default ``'1h'``.
        Set it via ``set_env_variable`` when a task is expected to sit
        paused longer than an hour; on timeout the task fails cleanly.

        Returns:
            Self return to allow chained setting calls.

        Raises:
            ValueError: If ``before``, ``after`` and ``on_error`` are all
                ``False`` (no barrier selected).

        Example:
          ::

            @dsl.pipeline
            def my_pipeline():
                task = my_component()
                task.set_debug_pause(after=True)

                task2 = my_component()
                task2.set_debug_pause(before=True)

                task3 = my_component()
                task3.set_debug_pause(on_error=True)
        """
        if not before and not after and not on_error:
            raise ValueError(
                "At least one of 'before', 'after' or 'on_error' must be "
                'True. Got before=False, after=False, on_error=False - '
                'nothing to pause on.'
            )

        if before:
            self.set_env_variable('KFP_DEBUG_PAUSE_BEFORE', 'true')
        if on_error:
            self.set_env_variable('KFP_DEBUG_PAUSE_ON_ERROR', 'true')
        elif after:
            self.set_env_variable('KFP_DEBUG_PAUSE_AFTER', 'true')

        return self

    @block_if_final()
    def set_container_image(
        self, name: Union[str, pipeline_channel.PipelineChannel]
    ) -> 'PipelineTask':
        """Sets the container image to use when executing this task.

        Takes precedence over the `base_image` specified in the `@component` decorator.

        Unlike `base_image`, this method supports dynamic values such as
        Pipeline Parameters or outputs from previous tasks, which are resolved at runtime.

        Args:
            name: The container image name as a static string (e.g., "python:3.11-alpine")
                or a dynamic reference (e.g., a PipelineParameter instance or
                a task output like `task.outputs['image_name']`).

        Returns:
            Self return to allow chained setting calls.
        """
        self._ensure_container_spec_exists()
        pipeline_channels = pipeline_channel.extract_pipeline_channels_from_any(
            name
        )

        if isinstance(name, pipeline_channel.PipelineChannel):
            name = str(name)

        self.container_spec.image = name

        if pipeline_channels:
            self.register_pipeline_channels(pipeline_channels)
        return self

    @block_if_final()
    def after(self, *tasks: AfterDependencyType) -> 'PipelineTask':
        """Specifies an explicit dependency on other tasks by requiring this
        task be executed after other tasks finish completion.

        Args:
            *tasks: Upstream dependencies after which this task should be
                executed. Each dependency must be either a ``PipelineTask`` or
                a ``dsl.ExitHandler`` group.

        Returns:
            Self return to allow chained setting calls.

        Example:
          ::

            @dsl.pipeline(name='my-pipeline')
            def my_pipeline():
                task1 = my_component(text='1st task')
                task2 = my_component(text='2nd task').after(task1)
        """
        from kfp.dsl import tasks_group

        # Validate every argument before recording anything, so a failing
        # call leaves the task's dependencies unchanged.
        dependency_names = []
        for task in tasks:
            if task is self:
                raise ValueError(
                    f"Task '{self.name}' cannot depend on itself. "
                    'Remove it from its own ".after()" call.'
                )
            if isinstance(task, (PipelineTask, tasks_group.ExitHandler)):
                dependency_names.append(task.name)
            elif isinstance(task, tasks_group.TasksGroup):
                raise ValueError(
                    f'".after()" on task group "{task.name}" of type '
                    f'dsl.{task.__class__.__name__} is not supported. Only '
                    'dsl.ExitHandler groups can be used as .after() '
                    'dependencies.'
                )
            else:
                raise ValueError(
                    'PipelineTask.after() only supports PipelineTask and '
                    f'dsl.ExitHandler dependencies. Got '
                    f'{task.__class__.__name__}.'
                )

        for dependency_name in dependency_names:
            self._run_after.append(dependency_name)
            self._task_spec.dependent_tasks.append(dependency_name)
        return self

    @block_if_final()
    def ignore_upstream_failure(self) -> 'PipelineTask':
        """Wait for all specified upstream tasks to finish. The task remains
        eligible to run even if one or more upstream tasks failed.

        This method effectively turns the caller task into an exit task
        if the caller task has upstream dependencies.

        If the task has no upstream tasks, either via data exchange or an explicit dependency via .after(), this method has no effect.

        Returns:
            Self return to allow chained setting calls.

        Example:
          ::

            @dsl.pipeline()
            def my_pipeline(text: str = 'message'):
                task = fail_op(message=text)
                clean_up_task = print_op(
                    message=task.output).ignore_upstream_failure()
        """

        for input_spec_name, input_spec in (
            self.component_spec.inputs or {}
        ).items():
            if type_utils.is_task_final_status_type(input_spec.type):
                continue
            argument_value = self._inputs.get(input_spec_name)
            if argument_value is None:
                continue
            if (
                (isinstance(argument_value, pipeline_channel.PipelineChannel))
                and (not input_spec.optional)
                and (argument_value.task_name is not None)
            ):
                raise ValueError(
                    f'Tasks can only use .ignore_upstream_failure() if all input parameters that accept arguments created by an upstream task have a default value, in case the upstream task fails to produce its output. Input parameter task {self.name!r}`s {input_spec_name!r} argument is an output of an upstream task {argument_value.task_name!r}, but {input_spec_name!r} has no default value.'
                )
            upstream_task_name = _static_list_upstream_task_name(
                argument_value, input_spec
            )
            if not input_spec.optional and upstream_task_name is not None:
                raise ValueError(
                    f'Tasks can only use .ignore_upstream_failure() if all inputs that accept outputs of upstream tasks have a default value, in case an upstream task fails to produce its output. Input {input_spec_name!r} of task {self.name!r} is a list that contains an output of upstream task {upstream_task_name!r}, but {input_spec_name!r} has no default value.'
                )

        self._ignore_upstream_failure_tag = True

        return self


def check_primitive_placeholder_is_used_for_correct_io_type(
    inputs_dict: Dict[str, structures.InputSpec],
    outputs_dict: Dict[str, structures.OutputSpec],
    arg: Union[placeholders.CommandLineElement, Any],
):
    """Validates input/output placeholders refer to an input/output with an
    appropriate type for the placeholder. Validates structured placeholders in
    container components before their conversion to IR strings.

    Args:
        inputs_dict: The existing input names.
        outputs_dict: The existing output names.
        arg: The command line element, which may be a placeholder.
    """
    if isinstance(arg, placeholders.InputValuePlaceholder):
        input_name = arg.input_name
        if not type_utils.is_parameter_type(inputs_dict[input_name].type):
            raise TypeError(
                f'Input "{input_name}" with type '
                f'"{inputs_dict[input_name].type}" cannot be paired with '
                'InputValuePlaceholder.'
            )

    elif isinstance(
        arg,
        (placeholders.InputUriPlaceholder, placeholders.InputPathPlaceholder),
    ):
        input_name = arg.input_name
        if type_utils.is_parameter_type(inputs_dict[input_name].type):
            raise TypeError(
                f'Input "{input_name}" with type '
                f'"{inputs_dict[input_name].type}" cannot be paired with '
                f'{arg.__class__.__name__}.'
            )

    elif isinstance(arg, placeholders.OutputUriPlaceholder):
        output_name = arg.output_name
        if type_utils.is_parameter_type(outputs_dict[output_name].type):
            raise TypeError(
                f'Output "{output_name}" with type '
                f'"{outputs_dict[output_name].type}" cannot be paired with '
                f'{arg.__class__.__name__}.'
            )
    elif isinstance(arg, placeholders.IfPresentPlaceholder):
        all_normalized_args: List[placeholders.CommandLineElement] = []
        if arg.then is None:
            pass
        elif isinstance(arg.then, list):
            all_normalized_args.extend(arg.then)
        else:
            all_normalized_args.append(arg.then)

        if arg.else_ is None:
            pass
        elif isinstance(arg.else_, list):
            all_normalized_args.extend(arg.else_)
        else:
            all_normalized_args.append(arg.else_)

        for arg in all_normalized_args:
            check_primitive_placeholder_is_used_for_correct_io_type(
                inputs_dict, outputs_dict, arg
            )
    elif isinstance(arg, placeholders.ConcatPlaceholder):
        for arg in arg.items:
            check_primitive_placeholder_is_used_for_correct_io_type(
                inputs_dict, outputs_dict, arg
            )
