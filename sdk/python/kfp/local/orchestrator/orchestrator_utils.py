import copy
import math
import re
from typing import Any, Dict, List, Optional, Union

from kfp.local import io
from kfp.pipeline_spec import pipeline_spec_pb2

from . import parameter_values

Outputs = Dict[str, Any]

# CEL field names are identifiers. The backend's CEL parser rejects these
# keywords as field names and accepts every other identifier.
_CEL_IDENTIFIER = re.compile(r'[_a-zA-Z][_a-zA-Z0-9]*')
_CEL_FIELD_KEYWORDS = frozenset({'false', 'in', 'null', 'true'})
# The gRPC code the backend reports in a failed task's final status.
_UNKNOWN_ERROR_CODE = 2
# The producer statuses for which the backend treats an output as missing
# rather than as an error.
_MISSING_OUTPUT_STATUSES = frozenset({'FAILED', 'SKIPPED'})
# Marks an input that is left out of a task's arguments, as the backend omits
# an optional input that has no value, so the component uses its own default.
_OMITTED = object()


class MissingUpstreamOutputError(ValueError):
    """A referenced task output is missing because its producer failed or was
    skipped.

    A task that tolerates missing upstream outputs uses its input's
    default instead, as the backend does.
    """

    def __init__(self, producer_task: str, output_key: str):
        super().__init__(
            f'Upstream task {producer_task} did not produce output '
            f'{output_key}.'
        )
        self.producer_task = producer_task
        self.output_key = output_key


class UnsetParentInputError(ValueError):
    """An input is bound to a parent input that is unset, such as an optional
    pipeline input left out.

    This mirrors the backend's ErrResolvedParameterNull and
    ErrResolvedArtifactNull: an optional input then takes its default or
    is left out, and anything else fails.
    """

    def __init__(self, input_name: str, parent_input: str):
        super().__init__(
            f'Input {input_name} is bound to parent input {parent_input}, '
            'which is unset.'
        )
        self.parent_input = parent_input


def tolerates_missing_upstream_outputs(
    task_spec: pipeline_spec_pb2.PipelineTaskSpec,
) -> bool:
    """Returns whether a missing upstream output takes the input's default, or
    leaves the input out, instead of failing the task.

    That is so for a task that runs once its upstream tasks complete,
    whether or not they succeeded, as exit tasks and tasks using
    ``.ignore_upstream_failure()`` do. The backend applies the same rule
    once every upstream task of the task is final, and local upstream
    tasks always are when the task runs.
    """
    return (
        task_spec.trigger_policy.strategy
        == pipeline_spec_pb2.PipelineTaskSpec.TriggerPolicy.TriggerStrategy.ALL_UPSTREAM_TASKS_COMPLETED
    )


def _get_task_output(
    io_store: io.IOStore,
    producer_task: str,
    output_key: str,
) -> Any:
    """Gets a task output, reporting whether a missing one is due to its
    producer failing or being skipped.

    Like the backend, an output is missing only when the producer's
    recorded status is FAILED or SKIPPED. A producer that succeeded
    without the output, or that has no recorded status, is an error.

    Raises:
        MissingUpstreamOutputError: If the output is missing and its
            producer failed or was skipped.
        ValueError: If the output can't be found otherwise.
    """
    try:
        return io_store.get_task_output(producer_task, output_key)
    except ValueError:
        if _recorded_status(io_store, producer_task) not in (
            _MISSING_OUTPUT_STATUSES
        ):
            raise
        raise MissingUpstreamOutputError(producer_task, output_key) from None


def _recorded_status(io_store: io.IOStore, task_name: str) -> Optional[str]:
    """Returns the recorded status of a task, or None if it has none."""
    try:
        return io_store.get_task_status(task_name)
    except ValueError:
        return None


def _parse_json_string_value(value: Any) -> Any:
    """Returns ``parseJson(string_value)`` for a parameter value.

    The backend binds ``string_value`` to the value's JSON text, which is
    empty for a null value.

    Raises:
        ValueError: If the value is null or not valid JSON.
    """
    if isinstance(value, str):
        return parameter_values.load_json(value)
    if value is None:
        raise ValueError('Cannot parse JSON from a null value.')
    if isinstance(value, float) and not math.isfinite(value):
        # The backend's JSON text for NaN or an infinity is not valid JSON.
        raise ValueError(f'Invalid JSON number "{value}".')
    return value


def _require_non_null(value: Any, expression: str) -> Any:
    """Rejects a null selection, which the backend can't convert to a parameter
    value."""
    if value is None:
        raise ValueError(f'Selector "{expression}" selected a null value.')
    return value


class OrchestratorUtils:
    @staticmethod
    def _select_struct_fields(value: Any, expression: str) -> Any:
        """Selects a dotted field path such as ``struct_value.a.b``.

        Mirrors the backend's CEL evaluation, which binds ``struct_value``
        only to struct values. A JSON string is not decoded; use
        ``parseJson(string_value)`` for that.

        Raises:
            ValueError: If the path isn't a valid CEL field path or the
                selection is null.
            KeyError: If a field on the path is missing.
            TypeError: If the value or a non-final path segment is not a
                struct.
        """
        field_names = expression.split('.')[1:]
        for field_name in field_names:
            if (
                not _CEL_IDENTIFIER.fullmatch(field_name)
                or field_name in _CEL_FIELD_KEYWORDS
            ):
                raise ValueError(f'Invalid field path "{expression}".')
        if not isinstance(value, dict):
            raise TypeError(
                f'"{expression}" requires a struct value, got '
                f'{type(value).__name__}.'
            )
        for field_name in field_names:
            if not isinstance(value, dict):
                raise TypeError(
                    f'Cannot select field "{field_name}" from '
                    f'{type(value).__name__} in "{expression}".'
                )
            value = value[field_name]
        return _require_non_null(value, expression)

    @classmethod
    def _apply_strict_selector(cls, value: Any, expression: str) -> Any:
        """Applies a parameter expression selector as the backend does, raising
        on any failure.

        Supports ``struct_value`` field paths and ``parseJson(string_value)``
        followed by quoted-key or non-negative index accessors, matching the
        backend's CEL semantics for these forms. Other CEL syntax, including
        escape sequences in keys, is rejected rather than approximated. The
        selection has the backend's float64 numbers.

        Raises:
            ValueError: If the selector is unsupported, the value is not
                valid JSON, or the selection is null.
            KeyError: If a selected field is missing.
            IndexError: If a selected index is out of range.
            TypeError: If an accessor does not match the value type.
        """
        if expression == 'struct_value' or expression.startswith(
            'struct_value.'
        ):
            selection = cls._select_struct_fields(value, expression)
        else:
            selection = cls._select_parsed_json(value, expression)
        return parameter_values.as_float64_numbers(selection)

    @staticmethod
    def _select_parsed_json(value: Any, expression: str) -> Any:
        """Selects a ``parseJson(string_value)`` accessor path such as
        ``parseJson(string_value)["a"][0]``.

        Raises:
            ValueError: If the selector is unsupported, the value is not
                valid JSON, or the selection is null.
            KeyError: If a selected field is missing.
            IndexError: If a selected index is out of range.
            TypeError: If an accessor does not match the value type.
        """
        match = re.fullmatch(
            r'parseJson\(string_value\)((?:\[(?:"[^"\r\n]*"|[0-9]+)\])*)',
            expression,
        )
        if match is None:
            raise ValueError(
                f'Unsupported parameter expression selector "{expression}".'
            )
        if '\\' in match.group(1):
            raise ValueError(
                'Escape sequences in selector keys are not supported in '
                f'local execution: "{expression}".'
            )
        value = _parse_json_string_value(value)
        for accessor in re.finditer(
            r'\[(?:"([^"\r\n]*)"|([0-9]+))\]', match.group(1)
        ):
            field_name, index = accessor.groups()
            if field_name is not None:
                if not isinstance(value, dict):
                    raise TypeError(
                        f'Cannot select field "{field_name}" from '
                        f'{type(value).__name__} in "{expression}".'
                    )
                value = value[field_name]
            else:
                if not isinstance(value, list):
                    raise TypeError(
                        f'Cannot select index {index} from '
                        f'{type(value).__name__} in "{expression}".'
                    )
                value = value[int(index)]
        return _require_non_null(value, expression)

    @classmethod
    def _resolve_parameter_input_strictly(
        cls,
        input_name: str,
        input_spec: pipeline_spec_pb2.TaskInputsSpec.InputParameterSpec,
        io_store: io.IOStore,
    ) -> Any:
        """Resolves a parameter input that must have a value, such as loop
        items or a condition input.

        Raises:
            ValueError: If the input resolves to a null value, or fails as
                in ``_resolve_parameter_input``.
            KeyError, IndexError, TypeError: If its selector fails.
        """
        value = cls._resolve_parameter_input(input_name, input_spec, io_store)
        if value is None:
            raise ValueError(f'Input {input_name} resolved to a null value.')
        return value

    @staticmethod
    def _iterable_loop_items(items: Any) -> List[Any]:
        """Returns loop items the way the backend's getItems does.

        A list is iterated as is, a string is parsed as JSON and gives no
        items unless it holds a list, and any other value fails.

        Raises:
            ValueError: If the value can't be iterated or is invalid JSON.
        """
        if isinstance(items, list):
            return items
        if isinstance(items, str):
            parsed = parameter_values.load_json(items, protojson=True)
            return parsed if isinstance(parsed, list) else []
        raise ValueError(
            f'A value of type {type(items).__name__} cannot be iterated.'
        )

    @classmethod
    def join_user_inputs_and_defaults(
        cls,
        dag_arguments: Dict[str, Any],
        dag_inputs_spec: pipeline_spec_pb2.ComponentInputsSpec,
    ) -> Dict[str, Any]:
        """Collects user-provided arguments and default arguments (when no
        user- provided argument) into a dictionary. Returns the dictionary.

        An optional input without an argument or a default is null, which
        the backend treats as unset.

        Args:
            dag_arguments: The user-provided arguments to the DAG.
            dag_inputs_spec: The ComponentInputSpec for the DAG.

        Returns:
            The complete DAG inputs, with defaults included where the user-provided argument is missing.
        """
        from kfp.local import executor_output_utils

        copied_dag_arguments = copy.deepcopy(dag_arguments)

        for input_name, input_spec in dag_inputs_spec.parameters.items():
            if input_name in copied_dag_arguments:
                continue
            if input_spec.is_optional and not input_spec.HasField(
                'default_value'
            ):
                copied_dag_arguments[input_name] = None
            else:
                copied_dag_arguments[input_name] = (
                    executor_output_utils.pb2_value_to_python(
                        input_spec.default_value
                    )
                )
        return copied_dag_arguments

    @classmethod
    def make_dag_io_store(
        cls,
        dag_arguments: Dict[str, Any],
        dag_inputs_spec: pipeline_spec_pb2.ComponentInputsSpec,
        parent_io_store: Optional[io.IOStore] = None,
    ) -> io.IOStore:
        """Returns the IOStore of a DAG run, chained to the enclosing scope so
        that nested references can walk up on miss.

        The DAG's inputs hold the arguments, with defaults where they are
        missing. An input without either is None, meaning unset, so that
        its lookups stop at this DAG as they do on the backend.

        Args:
            dag_arguments: The arguments to the DAG.
            dag_inputs_spec: The ComponentInputsSpec of the DAG.
            parent_io_store: The IOStore of the enclosing DAG, if any.

        Returns:
            The IOStore holding the DAG's inputs.
        """
        dag_inputs = cls.join_user_inputs_and_defaults(
            dag_arguments=dag_arguments,
            dag_inputs_spec=dag_inputs_spec,
        )
        for input_name in dag_inputs_spec.artifacts:
            dag_inputs.setdefault(input_name, None)
        io_store = io.IOStore(parent=parent_io_store)
        for input_name, value in dag_inputs.items():
            io_store.put_parent_input(input_name, value)
        return io_store

    @classmethod
    def _resolve_parameter_input(
        cls,
        input_name: str,
        input_spec: pipeline_spec_pb2.TaskInputsSpec.InputParameterSpec,
        io_store: io.IOStore,
    ) -> Any:
        """Resolves a task parameter input and applies its selector as the
        backend does.

        A selector fails on a missing field or invalid JSON instead of
        passing the whole value on.

        Raises:
            UnsetParentInputError: If the input is bound to an unset parent
                input, which the backend checks before any selector.
            ValueError: If the input can't be resolved.
            KeyError, IndexError, TypeError: If its selector fails.
        """
        if input_spec.HasField('parameter_list'):
            return cls._resolve_parameter_list(input_name, input_spec, io_store)
        value = cls._resolve_parameter_binding(input_name, input_spec, io_store)
        if value is None and input_spec.HasField('component_input_parameter'):
            raise UnsetParentInputError(
                input_name, input_spec.component_input_parameter
            )
        selector = input_spec.parameter_expression_selector
        if not selector:
            return value
        return cls._apply_strict_selector(value, selector)

    @staticmethod
    def _resolve_parameter_binding(
        input_name: str,
        input_spec: pipeline_spec_pb2.TaskInputsSpec.InputParameterSpec,
        io_store: io.IOStore,
    ) -> Any:
        """Resolves a scalar parameter input binding without its selector."""
        from kfp.local import executor_output_utils

        if input_spec.HasField('runtime_value'):
            if input_spec.runtime_value.WhichOneof('value') != 'constant':
                raise ValueError('Expected constant.')
            return executor_output_utils.pb2_value_to_python(
                input_spec.runtime_value.constant
            )

        if input_spec.HasField('task_output_parameter'):
            return _get_task_output(
                io_store,
                input_spec.task_output_parameter.producer_task,
                input_spec.task_output_parameter.output_parameter_key,
            )

        if input_spec.HasField('component_input_parameter'):
            return io_store.get_parent_input(
                input_spec.component_input_parameter
            )

        if input_spec.HasField('task_final_status'):
            producer_task = input_spec.task_final_status.producer_task
            # Every local task records its outcome. Like the backend, fail
            # rather than guess the status of a task that has none.
            task_status_str = io_store.get_task_status(producer_task)
            error_info = {}
            if task_status_str == 'FAILED':
                error_info = {
                    'code': _UNKNOWN_ERROR_CODE,
                    'message': f'Task {producer_task} failed.',
                }
            return {
                'state': task_status_str,
                'pipeline_job_resource_name': f'local-pipeline-{producer_task}',
                'pipeline_task_name': producer_task,
                'error': error_info,
            }

        raise ValueError(f'Missing input for parameter {input_name}.')

    @classmethod
    def _resolve_parameter_list(
        cls,
        input_name: str,
        input_spec: pipeline_spec_pb2.TaskInputsSpec.InputParameterSpec,
        io_store: io.IOStore,
    ) -> List[Any]:
        """Resolves a static parameter list.

        Raises:
            ValueError: If the list or an item is invalid or can't be
                resolved.
            KeyError, IndexError, TypeError: If an item's selector fails.
        """
        from kfp.local import executor_output_utils

        # These mirror the backend's static list validation
        # (backend/src/v2/compiler/static_list.go).
        if input_spec.parameter_expression_selector:
            raise ValueError(
                f'Static list for parameter {input_name} cannot use an '
                'outer parameter expression selector.'
            )
        if all(
            item.HasField('constant')
            for item in input_spec.parameter_list.items
        ):
            raise ValueError(
                f'Static list for parameter {input_name} must contain at '
                'least one reference item.'
            )
        values = []
        for index, item in enumerate(input_spec.parameter_list.items):
            if item.HasField('constant'):
                if item.parameter_expression_selector:
                    raise ValueError(
                        f'Static list item {index} for parameter '
                        f'{input_name} cannot apply a selector to a '
                        'constant.'
                    )
                constant = executor_output_utils.pb2_value_to_python(
                    item.constant
                )
                if constant is None:
                    raise ValueError(
                        f'Static list item {index} for parameter '
                        f'{input_name} must not be null.'
                    )
                values.append(constant)
                continue
            if item.HasField('task_output_parameter'):
                value = _get_task_output(
                    io_store,
                    item.task_output_parameter.producer_task,
                    item.task_output_parameter.output_parameter_key,
                )
            elif item.HasField('component_input_parameter'):
                value = io_store.get_parent_input(
                    item.component_input_parameter
                )
                # The backend can't resolve a null parent input, such as
                # an optional pipeline input left unset.
                if value is None:
                    raise ValueError(
                        f'Static list item {index} for parameter '
                        f'{input_name} resolved to a null value.'
                    )
            else:
                raise ValueError(
                    f'Missing static list item for parameter {input_name}.'
                )
            if item.parameter_expression_selector:
                value = cls._apply_strict_selector(
                    value, item.parameter_expression_selector
                )
            if isinstance(value, (list, dict)):
                raise ValueError(
                    f'Static list item {index} for parameter {input_name} '
                    'must resolve to a scalar value.'
                )
            values.append(value)
        return values

    @classmethod
    def _resolve_artifact_input(
        cls,
        input_name: str,
        input_spec: pipeline_spec_pb2.TaskInputsSpec.InputArtifactSpec,
        io_store: io.IOStore,
    ) -> Any:
        """Resolves a task artifact input.

        Raises:
            UnsetParentInputError: If the input is bound to an unset parent
                input.
            ValueError: If the input can't be resolved.
        """
        if input_spec.HasField('task_output_artifact'):
            return _get_task_output(
                io_store,
                input_spec.task_output_artifact.producer_task,
                input_spec.task_output_artifact.output_artifact_key,
            )

        if input_spec.HasField('component_input_artifact'):
            artifact = io_store.get_parent_input(
                input_spec.component_input_artifact
            )
            if artifact is None:
                raise UnsetParentInputError(
                    input_name, input_spec.component_input_artifact
                )
            return artifact

        if input_spec.HasField('artifact_list'):
            if not input_spec.artifact_list.items:
                raise ValueError(
                    f'Static list for artifact {input_name} must contain at '
                    'least one item.'
                )
            artifacts = []
            for index, item in enumerate(input_spec.artifact_list.items):
                if item.HasField('task_output_artifact'):
                    artifact = _get_task_output(
                        io_store,
                        item.task_output_artifact.producer_task,
                        item.task_output_artifact.output_artifact_key,
                    )
                elif item.HasField('component_input_artifact'):
                    artifact = io_store.get_parent_input(
                        item.component_input_artifact
                    )
                    # Like the backend's ErrResolvedArtifactNull, an unset
                    # parent input can't be a list member.
                    if artifact is None:
                        raise ValueError(
                            f'Static list item {index} for artifact '
                            f'{input_name} resolved to a null value.'
                        )
                else:
                    raise ValueError(
                        f'Missing static list item for artifact {input_name}.'
                    )
                artifacts.append(artifact)
            return artifacts

        raise ValueError(f'Missing input for artifact {input_name}.')

    @classmethod
    def make_task_arguments(
        cls,
        task_inputs_spec: pipeline_spec_pb2.TaskInputsSpec,
        io_store: io.IOStore,
        input_definitions: Optional[
            pipeline_spec_pb2.ComponentInputsSpec
        ] = None,
        tolerate_missing_outputs: bool = False,
    ) -> Dict[str, Any]:
        """Obtains a dictionary of arguments required to execute the task
        corresponding to TaskInputsSpec.

        Args:
            task_inputs_spec: The TaskInputsSpec for the task.
            io_store: The IOStore of the current DAG. Used to obtain task arguments which come from upstream task outputs and parent component inputs.
            input_definitions: The input definitions of the task's
                component. When given, parameter values are converted or
                type checked for their inputs, as the backend does. An
                unset or missing value takes the input's default; without
                one, an optional input is left out and a required one fails.
            tolerate_missing_outputs: Whether an input referencing an
                output that a failed or skipped producer didn't write takes
                its default, or is left out when optional, instead of
                failing. See ``tolerates_missing_upstream_outputs``.

        Returns:
            The arguments for the task. Like the backend, an optional input
            without a value or a default is left out, so the component uses
            its own default.

        Raises:
            ValueError: If an input can't be resolved.
            KeyError: If a selector's field is missing.
            IndexError: If a selector's index is out of range.
            TypeError: If a selector doesn't match the value's type.
        """
        definitions = (
            input_definitions or pipeline_spec_pb2.ComponentInputsSpec()
        )
        task_arguments = {}
        for input_name, input_spec in task_inputs_spec.parameters.items():
            value = cls._parameter_argument(
                input_name,
                input_spec,
                io_store,
                definitions.parameters.get(input_name),
                tolerate_missing_outputs,
                normalize=input_definitions is not None,
            )
            if value is not _OMITTED:
                task_arguments[input_name] = value

        for input_name, input_spec in task_inputs_spec.artifacts.items():
            artifact = cls._artifact_argument(
                input_name,
                input_spec,
                io_store,
                definitions.artifacts.get(input_name),
                tolerate_missing_outputs,
            )
            if artifact is not _OMITTED:
                task_arguments[input_name] = artifact

        return task_arguments

    @classmethod
    def _parameter_argument(
        cls,
        input_name: str,
        input_spec: pipeline_spec_pb2.TaskInputsSpec.InputParameterSpec,
        io_store: io.IOStore,
        definition: Optional[
            pipeline_spec_pb2.ComponentInputsSpec.ParameterSpec
        ],
        tolerate_missing_outputs: bool,
        normalize: bool,
    ) -> Any:
        """Resolves the argument of a parameter input, or returns ``_OMITTED``
        to leave the input out.

        Raises:
            ValueError: If the input can't be resolved.
            KeyError, IndexError, TypeError: If its selector fails.
        """
        try:
            value = cls._resolve_parameter_input(
                input_name, input_spec, io_store
            )
        except MissingUpstreamOutputError as missing:
            if not tolerate_missing_outputs:
                raise
            return cls._value_for_missing_output(
                input_name, definition, missing
            )
        except UnsetParentInputError as unset:
            return cls._value_for_unset_parent_input(
                input_name, definition, unset
            )
        if normalize:
            value = cls._normalize_parameter_argument(
                input_name, input_spec, value, definition
            )
        return value

    @classmethod
    def _artifact_argument(
        cls,
        input_name: str,
        input_spec: pipeline_spec_pb2.TaskInputsSpec.InputArtifactSpec,
        io_store: io.IOStore,
        definition: Optional[
            pipeline_spec_pb2.ComponentInputsSpec.ArtifactSpec
        ],
        tolerate_missing_outputs: bool,
    ) -> Any:
        """Resolves the argument of an artifact input, or returns ``_OMITTED``
        to leave the input out.

        Raises:
            ValueError: If the input can't be resolved.
        """
        try:
            artifact = cls._resolve_artifact_input(
                input_name, input_spec, io_store
            )
        except MissingUpstreamOutputError as missing:
            if not tolerate_missing_outputs:
                raise
            return cls._value_for_missing_output(
                input_name, definition, missing
            )
        except UnsetParentInputError as unset:
            return cls._value_for_unset_parent_input(
                input_name, definition, unset
            )
        return artifact

    @staticmethod
    def _value_for_unset_parent_input(
        input_name: str,
        definition: Optional[
            Union[
                pipeline_spec_pb2.ComponentInputsSpec.ParameterSpec,
                pipeline_spec_pb2.ComponentInputsSpec.ArtifactSpec,
            ]
        ],
        unset: UnsetParentInputError,
    ) -> Any:
        """Returns the default of an optional input bound to an unset parent
        input, or ``_OMITTED`` without one.

        Raises:
            ValueError: If the input is required or has no definition.
        """
        from kfp.local import executor_output_utils

        if definition is None or not definition.is_optional:
            raise ValueError(
                f'Input {input_name} is required, but parent input '
                f'{unset.parent_input} is unset.'
            ) from unset
        if isinstance(
            definition, pipeline_spec_pb2.ComponentInputsSpec.ParameterSpec
        ) and definition.HasField('default_value'):
            return executor_output_utils.pb2_value_to_python(
                definition.default_value
            )
        return _OMITTED

    @staticmethod
    def _value_for_missing_output(
        input_name: str,
        definition: Optional[
            Union[
                pipeline_spec_pb2.ComponentInputsSpec.ParameterSpec,
                pipeline_spec_pb2.ComponentInputsSpec.ArtifactSpec,
            ]
        ],
        missing: MissingUpstreamOutputError,
    ) -> Any:
        """Returns the default of an input whose upstream output is missing, or
        ``_OMITTED`` to leave an optional input out.

        Raises:
            ValueError: If the input is required and has no default.
        """
        from kfp.local import executor_output_utils

        if isinstance(
            definition, pipeline_spec_pb2.ComponentInputsSpec.ParameterSpec
        ) and definition.HasField('default_value'):
            return executor_output_utils.pb2_value_to_python(
                definition.default_value
            )
        if definition is not None and definition.is_optional:
            return _OMITTED
        raise ValueError(
            f'Input {input_name} has no default value, and upstream task '
            f'{missing.producer_task} did not produce output '
            f'{missing.output_key}.'
        ) from missing

    @staticmethod
    def _normalize_parameter_argument(
        input_name: str,
        input_spec: pipeline_spec_pb2.TaskInputsSpec.InputParameterSpec,
        value: Any,
        definition: Optional[
            pipeline_spec_pb2.ComponentInputsSpec.ParameterSpec
        ],
    ) -> Any:
        """Converts or checks a resolved parameter value for its input, as the
        backend does.

        Raises:
            ValueError: If the value doesn't fit its input.
        """
        if input_spec.HasField('parameter_list'):
            if definition is None:
                raise ValueError(
                    f'Static parameter list {input_name} has no input '
                    'definition.'
                )
            if (
                definition.parameter_type
                != pipeline_spec_pb2.ParameterType.LIST
            ):
                raise ValueError(
                    f'Static parameter list {input_name} requires a LIST input.'
                )
            return value
        # Constants already have their input's type, and the backend doesn't
        # convert loop items, which the local runner passes as constants. A
        # value selected from a constant can have any type.
        if definition is None or (
            input_spec.HasField('runtime_value')
            and not input_spec.parameter_expression_selector
        ):
            return value
        return parameter_values.normalize_input_value(
            input_name, value, definition
        )

    @classmethod
    def get_dag_output_parameters(
        cls,
        dag_outputs_spec: pipeline_spec_pb2.DagOutputsSpec,
        io_store: io.IOStore,
    ) -> Dict[str, Any]:
        """Gets the DAG output parameter values from a DagOutputsSpec and the
        DAG's IOStore.

        Args:
            dag_outputs_spec: DagOutputsSpec corresponding to the DAG.
            io_store: IOStore corresponding to the DAG.

        Returns:
            The DAG output parameters.
        """
        outputs = {}
        for (
            root_output_key,
            parameter_selector_spec,
        ) in dag_outputs_spec.parameters.items():
            kind = parameter_selector_spec.WhichOneof('kind')
            if kind == 'value_from_parameter':
                value_from_parameter = (
                    parameter_selector_spec.value_from_parameter
                )
                outputs[root_output_key] = io_store.get_task_output(
                    value_from_parameter.producer_subtask,
                    value_from_parameter.output_parameter_key,
                )
            elif kind == 'value_from_oneof':
                # Pick the output from whichever conditional branch
                # actually produced a value
                oneof_spec = parameter_selector_spec.value_from_oneof
                found_values = []
                for selector in oneof_spec.parameter_selectors:
                    try:
                        value = io_store.get_task_output(
                            selector.producer_subtask,
                            selector.output_parameter_key,
                        )
                        found_values.append(value)
                    except (KeyError, ValueError):
                        # This branch didn't execute, skip it
                        continue
                if len(found_values) == 1:
                    outputs[root_output_key] = found_values[0]
                elif len(found_values) == 0:
                    raise ValueError(
                        f"No value available for 'dsl.OneOf' output "
                        f"'{root_output_key}'. None of the conditional "
                        f'branches produced an output.'
                    )
                else:
                    raise ValueError(
                        f"Multiple values available for 'dsl.OneOf' output "
                        f"'{root_output_key}'. Expected exactly one."
                    )
            else:
                raise ValueError(
                    f"Got unknown 'parameter_selector_spec' kind: {kind}"
                )
        return outputs

    @classmethod
    def get_dag_output_artifacts(
        cls,
        dag_outputs_spec: pipeline_spec_pb2.DagOutputsSpec,
        io_store: io.IOStore,
    ) -> Dict[str, Any]:
        """Gets the DAG output artifact values from a DagOutputsSpec and the
        DAG's IOStore.

        Args:
            dag_outputs_spec: DagOutputsSpec corresponding to the DAG.
            io_store: IOStore corresponding to the DAG.

        Returns:
            The DAG output artifacts.
        """
        outputs = {}
        for (
            root_output_key,
            artifact_selector_spec,
        ) in dag_outputs_spec.artifacts.items():
            len_artifact_selectors = len(
                artifact_selector_spec.artifact_selectors
            )
            if len_artifact_selectors != 1:
                raise ValueError(
                    f'Expected 1 artifact in ArtifactSelectorSpec. Got: {len_artifact_selectors}'
                )
            artifact_selector = artifact_selector_spec.artifact_selectors[0]
            outputs[root_output_key] = io_store.get_task_output(
                artifact_selector.producer_subtask,
                artifact_selector.output_artifact_key,
            )
        return outputs

    @classmethod
    def get_dag_outputs(
        cls,
        dag_outputs_spec: pipeline_spec_pb2.DagOutputsSpec,
        io_store: io.IOStore,
    ) -> Dict[str, Any]:
        """Gets the DAG output values from a DagOutputsSpec and the DAG's
        IOStore.

        Args:
            dag_outputs_spec: DagOutputsSpec corresponding to the DAG.
            io_store: IOStore corresponding to the DAG.

        Returns:
            The DAG outputs.
        """
        output_params = cls.get_dag_output_parameters(
            dag_outputs_spec=dag_outputs_spec,
            io_store=io_store,
        )
        output_artifacts = cls.get_dag_output_artifacts(
            dag_outputs_spec=dag_outputs_spec,
            io_store=io_store,
        )
        return {**output_params, **output_artifacts}

    @classmethod
    def get_available_dag_outputs(
        cls,
        dag_outputs_spec: pipeline_spec_pb2.DagOutputsSpec,
        io_store: io.IOStore,
    ) -> Dict[str, Any]:
        """Gets the outputs of a failed DAG that its children produced.

        The backend copies each child's outputs to the enclosing DAG when
        the child succeeds, so a failed DAG keeps them.

        Args:
            dag_outputs_spec: DagOutputsSpec corresponding to the DAG.
            io_store: IOStore corresponding to the DAG.

        Returns:
            The DAG outputs that could be resolved.
        """
        outputs = {}
        for output_key in [
            *dag_outputs_spec.parameters,
            *dag_outputs_spec.artifacts,
        ]:
            single_output_spec = pipeline_spec_pb2.DagOutputsSpec()
            if output_key in dag_outputs_spec.parameters:
                single_output_spec.parameters[output_key].CopyFrom(
                    dag_outputs_spec.parameters[output_key]
                )
            else:
                single_output_spec.artifacts[output_key].CopyFrom(
                    dag_outputs_spec.artifacts[output_key]
                )
            try:
                outputs.update(
                    cls.get_dag_outputs(single_output_spec, io_store)
                )
            except ValueError:
                continue
        return outputs
