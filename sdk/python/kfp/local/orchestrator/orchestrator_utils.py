import copy
import logging
import re
from typing import Any, Dict, List

from kfp.local import io
from kfp.pipeline_spec import pipeline_spec_pb2

Outputs = Dict[str, Any]

# CEL field names are identifiers. The backend's CEL parser rejects these
# keywords as field names and accepts every other identifier.
_CEL_IDENTIFIER = re.compile(r'[_a-zA-Z][_a-zA-Z0-9]*')
_CEL_FIELD_KEYWORDS = frozenset({'false', 'in', 'null', 'true'})


def _load_strict_json(value: str) -> Any:
    """Parses JSON as the backend's Go decoder does.

    Raises:
        ValueError: If the value is not valid JSON, uses NaN or Infinity, or
            has a number outside the float64 range anywhere in the document.
    """
    import json as json_module
    import math

    def reject_constant(token: str) -> Any:
        raise ValueError(f'Invalid JSON number "{token}".')

    def check_float64_range(token: str) -> None:
        if math.isinf(float(token)):
            raise ValueError(
                f'JSON number {token} is outside the float64 range.'
            )

    def parse_int(token: str) -> int:
        check_float64_range(token)
        return int(token)

    def parse_float(token: str) -> float:
        check_float64_range(token)
        return float(token)

    return json_module.loads(
        value,
        parse_constant=reject_constant,
        parse_int=parse_int,
        parse_float=parse_float,
    )


def _parse_json_string_value(value: Any) -> Any:
    """Returns ``parseJson(string_value)`` for a parameter value.

    The backend binds ``string_value`` to the value's JSON text, which is
    empty for a null value.

    Raises:
        ValueError: If the value is null or not valid JSON.
    """
    if isinstance(value, str):
        return _load_strict_json(value)
    if value is None:
        raise ValueError('Cannot parse JSON from a null value.')
    return value


def _require_non_null(value: Any, expression: str) -> Any:
    """Rejects a null selection, which the backend can't convert to a parameter
    value."""
    if value is None:
        raise ValueError(f'Selector "{expression}" selected a null value.')
    return value


class OrchestratorUtils:
    @classmethod
    def _apply_expression_selector(cls, value: Any, expression: str) -> Any:
        """Apply a parameter expression selector to extract a field from a
        value.

        Args:
            value: The value to extract from (typically a dict)
            expression: The expression selector (e.g., 'parseJson(string_value)["A_a"]')

        Returns:
            The extracted value
        """
        import json as json_module

        # Selection errors propagate so an unresolved value is never passed on.
        if expression == 'struct_value' or expression.startswith(
            'struct_value.'
        ):
            return cls._select_struct_fields(value, expression)

        try:
            # Handle parseJson expressions
            if expression.startswith('parseJson('):
                # Extract the field path from the expression
                # Expression format: parseJson(string_value)["field_name"]
                if '["' in expression and '"]' in expression:
                    start_idx = expression.find('["') + 2
                    end_idx = expression.find('"]')
                    field_name = expression[start_idx:end_idx]

                    # If value is already a dict, extract the field directly
                    if isinstance(value, dict):
                        if field_name in value:
                            return value[field_name]
                        else:
                            logging.warning(
                                f'Field "{field_name}" not found in value: {value}'
                            )
                            return value
                    # If value is a JSON string, parse it first
                    elif isinstance(value, str):
                        parsed_value = json_module.loads(value)
                        if field_name in parsed_value:
                            return parsed_value[field_name]
                        else:
                            logging.warning(
                                f'Field "{field_name}" not found in parsed value: {parsed_value}'
                            )
                            return value
                    else:
                        logging.warning(
                            f'Cannot parse JSON from value type: {type(value)}'
                        )
                        return value
                else:
                    # No field extraction, just parse JSON if string
                    if isinstance(value, str):
                        return json_module.loads(value)
                    else:
                        return value

            # Handle direct field access like item["field"]
            elif '[' in expression and ']' in expression:
                start_idx = expression.find('["') + 2
                end_idx = expression.find('"]')
                if start_idx > 1 and end_idx > start_idx:
                    field_name = expression[start_idx:end_idx]
                    if isinstance(value, dict):
                        if field_name in value:
                            return value[field_name]
                        else:
                            logging.warning(
                                f'Field "{field_name}" not found in value: {value}'
                            )

            # Default: return the value as-is
            return value

        except Exception as e:
            logging.warning(
                f'Failed to apply expression selector "{expression}": {e}'
            )
            return value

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
        """Applies a static list or loop items selector, raising on any
        failure.

        Supports ``struct_value`` field paths and ``parseJson(string_value)``
        followed by quoted-key or non-negative index accessors, matching the
        backend's CEL semantics for these forms. Other CEL syntax, including
        escape sequences in keys, is rejected rather than approximated.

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
            return cls._select_struct_fields(value, expression)

        match = re.fullmatch(
            r'parseJson\(string_value\)((?:\[(?:"[^"\r\n]*"|[0-9]+)\])*)',
            expression,
        )
        if match is None:
            raise ValueError(
                f'Unsupported static list item selector "{expression}".'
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
        """Resolves a parameter input binding and applies its selector as the
        backend does.

        Used for loop items and condition inputs, so a missing field
        fails instead of passing the whole value on.
        """
        selector = input_spec.parameter_expression_selector
        if not selector:
            return cls._resolve_parameter_input(
                input_name, input_spec, io_store
            )
        unselected_spec = copy.deepcopy(input_spec)
        unselected_spec.ClearField('parameter_expression_selector')
        value = cls._resolve_parameter_input(
            input_name, unselected_spec, io_store
        )
        return cls._apply_strict_selector(value, selector)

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
            parsed = _load_strict_json(items)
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

        Args:
            dag_arguments: The user-provided arguments to the DAG.
            dag_inputs_spec: The ComponentInputSpec for the DAG.

        Returns:
            The complete DAG inputs, with defaults included where the user-provided argument is missing.
        """
        from kfp.local import executor_output_utils

        copied_dag_arguments = copy.deepcopy(dag_arguments)

        for input_name, input_spec in dag_inputs_spec.parameters.items():
            if input_name not in copied_dag_arguments:
                copied_dag_arguments[input_name] = (
                    executor_output_utils.pb2_value_to_python(
                        input_spec.default_value
                    )
                )
        return copied_dag_arguments

    @classmethod
    def _resolve_parameter_input(
        cls,
        input_name: str,
        input_spec: pipeline_spec_pb2.TaskInputsSpec.InputParameterSpec,
        io_store: io.IOStore,
    ) -> Any:
        """Resolves a task parameter input."""
        from kfp.local import executor_output_utils

        if input_spec.HasField('runtime_value'):
            if input_spec.runtime_value.WhichOneof('value') != 'constant':
                raise ValueError('Expected constant.')
            return executor_output_utils.pb2_value_to_python(
                input_spec.runtime_value.constant
            )

        if input_spec.HasField('task_output_parameter'):
            return io_store.get_task_output(
                input_spec.task_output_parameter.producer_task,
                input_spec.task_output_parameter.output_parameter_key,
            )

        if input_spec.HasField('component_input_parameter'):
            parent_value = io_store.get_parent_input(
                input_spec.component_input_parameter
            )
            expression_selector = input_spec.parameter_expression_selector
            if expression_selector:
                logging.info(
                    f"Applying expression selector '{expression_selector}' to parent value: {parent_value}"
                )
                parent_value = cls._apply_expression_selector(
                    parent_value, expression_selector
                )
                logging.info(f'After expression selector: {parent_value}')
            return parent_value

        if input_spec.HasField('task_final_status'):
            producer_task = input_spec.task_final_status.producer_task
            try:
                task_status_str = io_store.get_task_status(producer_task)
            except ValueError:
                task_status_str = 'SUCCEEDED'
            error_info = {}
            if task_status_str == 'FAILED':
                error_info = {
                    'code': 1,
                    'message': f'Task {producer_task} failed.',
                }
            return {
                'state': task_status_str,
                'pipeline_job_resource_name': f'local-pipeline-{producer_task}',
                'pipeline_task_name': producer_task,
                'error': error_info,
            }

        if input_spec.HasField('parameter_list'):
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
                    values.append(
                        executor_output_utils.pb2_value_to_python(item.constant)
                    )
                    continue
                if item.HasField('task_output_parameter'):
                    value = io_store.get_task_output(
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

        raise ValueError(f'Missing input for parameter {input_name}.')

    @classmethod
    def _resolve_artifact_input(
        cls,
        input_name: str,
        input_spec: pipeline_spec_pb2.TaskInputsSpec.InputArtifactSpec,
        io_store: io.IOStore,
    ) -> Any:
        """Resolves a task artifact input."""
        if input_spec.HasField('task_output_artifact'):
            return io_store.get_task_output(
                input_spec.task_output_artifact.producer_task,
                input_spec.task_output_artifact.output_artifact_key,
            )

        if input_spec.HasField('component_input_artifact'):
            return io_store.get_parent_input(
                input_spec.component_input_artifact
            )

        if input_spec.HasField('artifact_list'):
            if not input_spec.artifact_list.items:
                raise ValueError(
                    f'Static list for artifact {input_name} must contain at '
                    'least one item.'
                )
            artifacts = []
            for item in input_spec.artifact_list.items:
                if item.HasField('task_output_artifact'):
                    artifact = io_store.get_task_output(
                        item.task_output_artifact.producer_task,
                        item.task_output_artifact.output_artifact_key,
                    )
                elif item.HasField('component_input_artifact'):
                    artifact = io_store.get_parent_input(
                        item.component_input_artifact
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
    ) -> Dict[str, Any]:
        """Obtains a dictionary of arguments required to execute the task
        corresponding to TaskInputsSpec.

        Args:
            task_inputs_spec: The TaskInputsSpec for the task.
            io_store: The IOStore of the current DAG. Used to obtain task arguments which come from upstream task outputs and parent component inputs.

        Returns:
            The arguments for the task.
        """
        task_arguments = {}
        for input_name, input_spec in task_inputs_spec.parameters.items():
            task_arguments[input_name] = cls._resolve_parameter_input(
                input_name, input_spec, io_store
            )

        for input_name, input_spec in task_inputs_spec.artifacts.items():
            task_arguments[input_name] = cls._resolve_artifact_input(
                input_name, input_spec, io_store
            )

        return task_arguments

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
