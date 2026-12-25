#!/usr/bin/env python3
# Copyright 2024 The Kubeflow Authors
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
"""Enhanced DAG orchestrator with support for dsl.Condition and
dsl.ParallelFor."""

import ast
import concurrent.futures
import enum
import logging
import operator
import re
from typing import Any, Dict, List, Optional, Set, Tuple

from kfp.local import config, graph_utils, io, status
from kfp.pipeline_spec import pipeline_spec_pb2

from . import (
    cel_functions,
    parameter_values,
    task_executor,
    task_spec_utils,
)
from .orchestrator_utils import OrchestratorUtils

Outputs = Dict[str, Any]
# The compiler quotes an int, double or bool channel that it compares with a
# string (#15342). CEL can't parse that, so the backend fails the condition.
_QUOTED_CHANNEL = re.compile(
    r"'(?P<integer>int\()?inputs\.parameter_values\['[^']+'\](?(integer)\))'"
)
_CEL_CHANNEL = re.compile(r"inputs\.parameter_values\['([^']+)'\]")
_DIRECT_CHANNEL = re.compile(r'pipelinechannel--[a-zA-Z0-9_\-]+')
_CEL_NOT = re.compile(r'!\s*\(')
# Escapes the compiler emits in CEL string literals. Other backslashes are kept
# as written so conditions compiled before literals were escaped still match.
_CEL_STRING_ESCAPES = {'\\': '\\', "'": "'", '"': '"', 'n': '\n', 'r': '\r'}
_CEL_CONVERSIONS = {
    'int': cel_functions.to_int,
    'double': cel_functions.to_double,
}


@enum.unique
class TaskKind(str, enum.Enum):
    """Kinds of local tasks handled by the enhanced DAG orchestrator."""

    EXIT = 'exit'
    CONDITION = 'condition'
    PARALLEL_FOR = 'parallel_for'
    REGULAR = 'regular'


class ConditionError(Exception):
    """A condition task's condition can't be evaluated.

    The backend fails the condition task in this case, so this is not
    treated as a false condition.
    """


class ConditionInputError(ConditionError):
    """A condition task's input binding could not be resolved."""


class ConditionEvaluator:
    """Evaluates condition expressions for dsl.Condition support."""

    @staticmethod
    def _prepare_condition(
        condition: str,
        io_store: io.IOStore,
        task_inputs: Optional[pipeline_spec_pb2.TaskInputsSpec] = None,
        input_definitions: Optional[
            pipeline_spec_pb2.ComponentInputsSpec
        ] = None,
        task_arguments: Optional[Dict[str, Any]] = None,
    ) -> Tuple[str, Dict[str, Any]]:
        """Bind channel values and preserve compiler-emitted string data."""
        expression = []
        values = {}
        index = 0
        while index < len(condition):
            quoted = _QUOTED_CHANNEL.match(condition, index)
            if quoted:
                raise SyntaxError(
                    f'CEL cannot parse the quoted channel {quoted.group(0)}.'
                )
            channel = _CEL_CHANNEL.match(condition, index)
            direct = _DIRECT_CHANNEL.match(condition, index)
            if channel or direct:
                match = channel or direct
                reference = channel.group(1) if channel else direct.group(0)
                value = ConditionEvaluator._resolve_pipeline_channel(
                    reference,
                    io_store,
                    task_inputs,
                    input_definitions,
                    task_arguments,
                )
                if value is None:
                    raise ValueError(f'Could not resolve channel: {reference}')
                # The backend holds channel values as protobuf values, with
                # float64 numbers.
                value = parameter_values.as_float64_numbers(value)
                key = f'_channel_{len(values)}'
                values[key] = value
                expression.append(key)
                index = match.end()
                continue

            char = condition[index]
            if char in ("'", '"'):
                quote = char
                literal = []
                index += 1
                while index < len(condition) and condition[index] != quote:
                    if condition[index] == '\\' and index + 1 < len(condition):
                        next_char = condition[index + 1]
                        if next_char in _CEL_STRING_ESCAPES:
                            literal.append(_CEL_STRING_ESCAPES[next_char])
                            index += 2
                            continue
                    literal.append(condition[index])
                    index += 1
                if index == len(condition):
                    raise SyntaxError('Unterminated condition string')
                expression.append(repr(''.join(literal)))
                index += 1
                continue
            elif condition.startswith('&&', index):
                expression.append(' and ')
                index += 2
                continue
            elif condition.startswith('||', index):
                expression.append(' or ')
                index += 2
                continue
            elif match := _CEL_NOT.match(condition, index):
                expression.append('not (')
                index = match.end()
                continue
            else:
                expression.append(char)
            index += 1
        return ''.join(expression), values

    @staticmethod
    def _resolve_pipeline_channel(
        channel_ref: str,
        io_store: io.IOStore,
        task_inputs: Optional[pipeline_spec_pb2.TaskInputsSpec] = None,
        input_definitions: Optional[
            pipeline_spec_pb2.ComponentInputsSpec
        ] = None,
        task_arguments: Optional[Dict[str, Any]] = None,
    ) -> Any:
        """Resolve a pipeline channel reference to its actual value.

        Args:
            channel_ref: The pipeline channel reference string
            io_store: IOStore containing values
            task_inputs: The condition task's inputs. The backend evaluates
                conditions against these resolved inputs, so a channel bound
                there resolves through its binding.
            input_definitions: The input definitions of the condition task's
                component. The backend converts or checks a bound channel's
                value for its input before evaluating the condition.
            task_arguments: The condition task's resolved arguments. A
                channel among them takes its argument, which holds the
                default of an optional input bound to an unset parent input.

        Returns:
            The resolved value
        """
        if task_arguments is not None and channel_ref in task_arguments:
            return task_arguments[channel_ref]
        if task_inputs is not None and channel_ref in task_inputs.parameters:
            try:
                value = OrchestratorUtils._resolve_parameter_input_strictly(
                    channel_ref, task_inputs.parameters[channel_ref], io_store
                )
                if (
                    input_definitions is not None
                    and channel_ref in input_definitions.parameters
                ):
                    value = parameter_values.normalize_input_value(
                        channel_ref,
                        value,
                        input_definitions.parameters[channel_ref],
                    )
                return value
            except (ValueError, KeyError, IndexError, TypeError) as e:
                raise ConditionInputError(
                    f'Failed to resolve condition input {channel_ref}: {e}'
                ) from e

        # Remove the pipelinechannel-- prefix
        actual_ref = channel_ref.replace('pipelinechannel--', '')

        # Check if this is a task output reference
        if '-Output' in actual_ref or '--' in actual_ref:
            # Parse task output reference: task-name-Output or task-name--output-name
            if '--' in actual_ref:
                parts = actual_ref.split('--')
                output_task_name = parts[0]
                output_key = parts[1] if len(parts) > 1 else 'Output'
            else:
                parts = actual_ref.split('-Output')
                output_task_name = parts[0]
                output_key = 'Output'

            try:
                return io_store.get_task_output(output_task_name, output_key)
            except Exception:
                logging.warning(
                    f'Could not resolve task output: {output_task_name}.{output_key}'
                )
                return None
        else:
            # This is a parent input parameter
            # Try both the stripped name and the full pipelinechannel name
            # since IOStore keys may use either format depending on how
            # the sub-DAG's inputs are defined
            for key in [
                actual_ref,
                f'pipelinechannel--{actual_ref}',
                channel_ref,
            ]:
                try:
                    return io_store.get_parent_input(key)
                except (ValueError, KeyError):
                    continue
            logging.warning(f'Could not resolve parent input: {actual_ref}')
            return None

    @staticmethod
    def evaluate_condition(
        condition: str,
        io_store: io.IOStore,
        task_inputs: Optional[pipeline_spec_pb2.TaskInputsSpec] = None,
        input_definitions: Optional[
            pipeline_spec_pb2.ComponentInputsSpec
        ] = None,
        task_arguments: Optional[Dict[str, Any]] = None,
    ) -> bool:
        """Evaluate a condition without turning task outputs into Python code.

        Raises:
            ConditionError: If the condition can't be evaluated, which fails
                the condition task on the backend.
        """
        if not condition or not condition.strip():
            return True

        try:
            expression, values = ConditionEvaluator._prepare_condition(
                condition,
                io_store,
                task_inputs,
                input_definitions,
                task_arguments,
            )
            tree = ast.parse(expression, mode='eval')
            result = ConditionEvaluator._evaluate_node(tree.body, values)
        except (
            SyntaxError,
            TypeError,
            ValueError,
            KeyError,
            ZeroDivisionError,
            OverflowError,
        ) as e:
            raise ConditionError(
                f'Failed to evaluate condition {condition!r}: {e}'
            ) from e
        if not isinstance(result, bool):
            raise ConditionError(
                f'Condition {condition!r} did not evaluate to a bool.'
            )
        return result

    @staticmethod
    def _evaluate_node(node: ast.AST, values: Dict[str, Any]) -> Any:
        """Interpret the small expression subset generated by KFP conditions.

        Raises:
            CelError: If evaluating the expression fails as it does in CEL.
            ValueError: If the expression isn't supported.
        """
        if isinstance(node, ast.Constant):
            if isinstance(node.value, int) and not isinstance(node.value, bool):
                return cel_functions.int_literal(node.value)
            return node.value
        if isinstance(node, ast.Name):
            if node.id in values:
                return values[node.id]
            if node.id in ('true', 'True'):
                return True
            if node.id in ('false', 'False'):
                return False
            if node.id in ('null', 'None'):
                return None
            raise ValueError(f'Unsupported condition name: {node.id}')
        if isinstance(node, ast.BoolOp):
            return ConditionEvaluator._evaluate_logical_operation(node, values)
        if isinstance(node, ast.UnaryOp):
            operand = node.operand
            if (
                isinstance(node.op, ast.USub)
                and isinstance(operand, ast.Constant)
                and isinstance(operand.value, int)
                and not isinstance(operand.value, bool)
            ):
                # CEL reads a minus sign and the int literal after it as one
                # literal, which can be -2**63.
                return cel_functions.int_literal(-operand.value)
            value = ConditionEvaluator._evaluate_node(operand, values)
            if isinstance(node.op, ast.Not):
                if not isinstance(value, bool):
                    raise cel_functions.CelError('no such overload: !_')
                return not value
            if isinstance(node.op, ast.USub):
                try:
                    return -value
                except TypeError as e:
                    raise cel_functions.CelError('no such overload: -_') from e
        if isinstance(node, ast.Compare):
            orderings = {
                ast.Lt: operator.lt,
                ast.LtE: operator.le,
                ast.Gt: operator.gt,
                ast.GtE: operator.ge,
            }
            left = ConditionEvaluator._evaluate_node(node.left, values)
            for op, right_node in zip(node.ops, node.comparators):
                right = ConditionEvaluator._evaluate_node(right_node, values)
                if isinstance(op, ast.Eq):
                    matches = cel_functions.equals(left, right)
                elif isinstance(op, ast.NotEq):
                    matches = not cel_functions.equals(left, right)
                elif type(op) in orderings:
                    matches = cel_functions.order(
                        orderings[type(op)], left, right
                    )
                else:
                    raise ValueError('Unsupported condition comparison')
                if not matches:
                    return False
                left = right
            return True
        if isinstance(node, ast.Call) and isinstance(node.func, ast.Name):
            # The compiler converts channel values with CEL's int() and
            # double() only.
            conversion = _CEL_CONVERSIONS.get(node.func.id)
            if (
                conversion is not None
                and len(node.args) == 1
                and not node.keywords
            ):
                return conversion(
                    ConditionEvaluator._evaluate_node(node.args[0], values)
                )
        raise ValueError(
            f'Unsupported condition expression: {type(node).__name__}'
        )

    @staticmethod
    def _evaluate_logical_operation(
        node: ast.BoolOp, values: Dict[str, Any]
    ) -> bool:
        """Evaluates && or || as CEL does.

        CEL's logical operators are commutative: a failed operand doesn't
        fail && when another operand is false, or || when another operand
        is true. Every operand is evaluated, so unsupported syntax in any
        of them fails the condition, as it fails to compile on the backend.

        Raises:
            CelError: If an operand fails and no other operand decides the
                result.
        """
        deciding_value = isinstance(node.op, ast.Or)
        results = []
        error = None
        for operand in node.values:
            try:
                value = ConditionEvaluator._evaluate_node(operand, values)
            except cel_functions.CelError as e:
                error = error or e
                continue
            if not isinstance(value, bool):
                error = error or cel_functions.CelError(
                    'no such overload for a logical operator'
                )
                continue
            results.append(value)
        if deciding_value in results:
            return deciding_value
        if error is not None:
            raise error
        return not deciding_value


class ParallelExecutor:
    """Handles parallel execution of tasks for dsl.ParallelFor support."""

    def __init__(self, max_workers: int = None):
        """Initialize parallel executor.

        Args:
            max_workers: Maximum number of parallel workers. If None, uses conservative default.
        """
        # Use conservative default to avoid thread explosion with nested ParallelFor loops
        # Conservative max of 2 prevents exponential thread growth:
        # - 2 levels deep: 2 × 2 = 4 threads
        # - 3 levels deep: 2 × 2 × 2 = 8 threads
        self.conservative_max = 2
        # If max_workers not specified (None), use conservative default
        # If specified, still cap it to prevent thread explosion in nested loops
        if max_workers is None:
            self.max_workers = self.conservative_max
        else:
            # Cap user-specified max_workers at conservative maximum
            self.max_workers = min(max_workers, self.conservative_max)

    def execute_parallel_tasks(
        self,
        tasks: List[Tuple[str, pipeline_spec_pb2.PipelineTaskSpec]],
        pipeline_resource_name: str,
        components: Dict[str, pipeline_spec_pb2.ComponentSpec],
        executors: Dict[
            str, pipeline_spec_pb2.PipelineDeploymentConfig.ExecutorSpec
        ],
        io_store: io.IOStore,
        pipeline_root: str,
        runner: config.LocalRunnerType,
        unique_pipeline_id: str,
        fail_stack: List[str],
        parallelism_limit: int = 0,
    ) -> Tuple[Dict[str, Outputs], status.Status]:
        """Execute tasks in parallel with optional parallelism limit.

        Args:
            tasks: List of (task_name, task_spec) tuples to execute
            pipeline_resource_name: The root pipeline resource name
            components: Component specifications
            executors: Executor specifications
            io_store: IOStore for this execution context
            pipeline_root: Local pipeline root directory
            runner: Local runner configuration
            unique_pipeline_id: Unique pipeline identifier
            fail_stack: Mutable failure stack
            parallelism_limit: Maximum parallel executions (0 = unlimited)

        Returns:
            Tuple of (all_outputs, overall_status). all_outputs includes
            the outputs that failed tasks produced.
        """
        # Determine max_workers: use parallelism_limit if specified, otherwise use default
        requested_workers = (
            parallelism_limit if parallelism_limit > 0 else self.max_workers
        )
        # Always cap at conservative maximum to prevent thread explosion in nested loops
        max_workers = min(requested_workers, self.conservative_max)
        all_outputs = {}

        executor = concurrent.futures.ThreadPoolExecutor(
            max_workers=max_workers
        )
        try:
            # Submit all tasks
            future_to_task = {}
            for task_name, task_spec in tasks:
                future = executor.submit(
                    execute_task,
                    task_name=task_name,
                    task_spec=task_spec,
                    pipeline_resource_name=pipeline_resource_name,
                    components=components,
                    executors=executors,
                    io_store=io_store,
                    pipeline_root=pipeline_root,
                    runner=runner,
                    unique_pipeline_id=unique_pipeline_id,
                    fail_stack=fail_stack,
                )
                future_to_task[future] = task_name

            # Collect results. Every task runs to completion, and a failed
            # task keeps the outputs it produced, as on the backend.
            failed = False
            for future in concurrent.futures.as_completed(future_to_task):
                task_name = future_to_task[future]
                try:
                    outputs, task_status = future.result()
                except Exception as e:
                    logging.error(
                        f'Task {task_name} failed with exception: {e}'
                    )
                    outputs, task_status = {}, status.Status.FAILURE

                all_outputs[task_name] = outputs

                # Update IO store with outputs
                for key, output in outputs.items():
                    io_store.put_task_output(task_name, key, output)

                if task_status == status.Status.FAILURE and not failed:
                    fail_stack.append(task_name)
                    failed = True

            if failed:
                return all_outputs, status.Status.FAILURE
            return all_outputs, status.Status.SUCCESS
        finally:
            # Explicitly shutdown the executor and wait for threads to terminate
            executor.shutdown(wait=True)


def _has_valid_iterator(task_spec: pipeline_spec_pb2.PipelineTaskSpec) -> bool:
    """Check if a task spec has a valid iterator configuration for ParallelFor.

    Args:
        task_spec: The pipeline task specification

    Returns:
        True if this is a valid ParallelFor task, False otherwise
    """
    iterator_type = task_spec.WhichOneof('iterator')
    if not iterator_type:
        return False

    if iterator_type == 'parameter_iterator':
        param_iter = task_spec.parameter_iterator
        items_spec = param_iter.items
        # Check if the iterator has valid items configuration
        return items_spec.HasField('input_parameter') or items_spec.HasField(
            'raw'
        )
    elif iterator_type == 'artifact_iterator':
        artifact_iter = task_spec.artifact_iterator
        items_spec = artifact_iter.items
        # Check if the iterator has valid items configuration
        return bool(items_spec.input_artifact)

    return False


def _has_task_final_status_input(
    task_spec: pipeline_spec_pb2.PipelineTaskSpec,
) -> bool:
    """True if any parameter input carries a task_final_status reference.

    The compiler emits this exclusively for dsl.ExitHandler exit tasks.
    It is the signal that discriminates a real exit task from an
    `.ignore_upstream_failure()` task — both set
    `trigger_policy.strategy = ALL_UPSTREAM_TASKS_COMPLETED`, but only
    the former consumes PipelineTaskFinalStatus.
    """
    for param_spec in task_spec.inputs.parameters.values():
        if param_spec.HasField('task_final_status'):
            return True
    return False


def _parameter_loop_items(
    task_spec: pipeline_spec_pb2.PipelineTaskSpec,
    io_store: io.IOStore,
    task_arguments: Optional[Dict[str, Any]] = None,
) -> Any:
    """Resolves the value that a parameter iterator iterates over.

    Args:
        task_spec: The loop task's spec.
        io_store: The IOStore of the DAG that runs the loop.
        task_arguments: The loop task's resolved arguments. Items bound to
            one of them take its argument, which holds the default of an
            optional input bound to an unset parent input.

    Raises:
        ValueError, KeyError, IndexError, TypeError: If the items can't be
            resolved.
    """
    items_spec = task_spec.parameter_iterator.items
    if items_spec.HasField('raw'):
        # The backend decodes raw items with Go's encoding/json.
        return parameter_values.load_json(items_spec.raw)
    if not items_spec.HasField('input_parameter'):
        raise ValueError('Unknown items type.')
    param_name = items_spec.input_parameter
    if task_arguments is not None and param_name in task_arguments:
        return task_arguments[param_name]
    if param_name in task_spec.inputs.parameters:
        # Follow the loop task's binding, which can be a task output with any
        # key, a parent input, or an outer loop's item.
        return OrchestratorUtils._resolve_parameter_input_strictly(
            param_name, task_spec.inputs.parameters[param_name], io_store
        )
    if param_name.startswith('pipelinechannel--'):
        actual_param = param_name.replace('pipelinechannel--', '').replace(
            '-loop-item', ''
        )
        if '-Output' in actual_param:
            output_task_name = actual_param.split('-Output')[0]
            return io_store.get_task_output(output_task_name, 'Output')
        try:
            return io_store.get_parent_input(actual_param)
        except Exception:
            return io_store.get_parent_input(f'pipelinechannel--{actual_param}')
    return io_store.get_parent_input(param_name)


def _resolve_group_arguments(
    task_name: str,
    task_spec: pipeline_spec_pb2.PipelineTaskSpec,
    components: Dict[str, pipeline_spec_pb2.ComponentSpec],
    io_store: io.IOStore,
) -> Optional[Dict[str, Any]]:
    """Resolves the arguments of a condition or loop task before its condition
    or items, as the backend's drivers do.

    An input that the task's body uses thus fails the task even when the
    body doesn't run.

    Returns:
        The task's arguments, or None if an input can't be resolved, which
        is logged as the task's failure.
    """
    try:
        return task_spec_utils.build_nested_dag_arguments(
            task_name=task_name,
            task_spec=task_spec,
            component_spec=components[task_spec.component_ref.name],
            io_store=io_store,
        )
    except task_executor.INPUT_RESOLUTION_ERRORS as e:
        task_executor.fail_input_resolution(task_name, e)
        return None


def _run_condition_task(
    task_name: str,
    task_spec: pipeline_spec_pb2.PipelineTaskSpec,
    condition_evaluator: ConditionEvaluator,
    pipeline_resource_name: str,
    components: Dict[str, pipeline_spec_pb2.ComponentSpec],
    executors: Dict[
        str, pipeline_spec_pb2.PipelineDeploymentConfig.ExecutorSpec
    ],
    io_store: io.IOStore,
    pipeline_root: str,
    runner: config.LocalRunnerType,
    unique_pipeline_id: str,
    fail_stack: List[str],
) -> Optional[Tuple[Outputs, status.Status]]:
    """Runs a task that has a trigger condition, such as a dsl.If, dsl.Elif or
    dsl.Else branch.

    Returns:
        The task's outputs and status, or None if its condition is false.
    """
    task_arguments = _resolve_group_arguments(
        task_name, task_spec, components, io_store
    )
    if task_arguments is None:
        return {}, status.Status.FAILURE

    try:
        should_execute = condition_evaluator.evaluate_condition(
            task_spec.trigger_policy.condition,
            io_store,
            task_spec.inputs,
            components[task_spec.component_ref.name].input_definitions,
            task_arguments,
        )
    except ConditionError as e:
        logging.error(f'Condition task {task_name} failed: {e}')
        return {}, status.Status.FAILURE

    if not should_execute:
        logging.info(
            f'Skipping conditional task {task_name} '
            '(condition evaluated to False)'
        )
        return None

    return execute_task(
        task_name=task_name,
        task_spec=task_spec,
        pipeline_resource_name=pipeline_resource_name,
        components=components,
        executors=executors,
        io_store=io_store,
        pipeline_root=pipeline_root,
        runner=runner,
        unique_pipeline_id=unique_pipeline_id,
        fail_stack=fail_stack,
        dag_arguments=task_arguments,
    )


def _run_parallel_for_task(
    task_name: str,
    task_spec: pipeline_spec_pb2.PipelineTaskSpec,
    pipeline_resource_name: str,
    components: Dict[str, pipeline_spec_pb2.ComponentSpec],
    executors: Dict[
        str, pipeline_spec_pb2.PipelineDeploymentConfig.ExecutorSpec
    ],
    io_store: io.IOStore,
    pipeline_root: str,
    runner: config.LocalRunnerType,
    unique_pipeline_id: str,
    fail_stack: List[str],
    parallel_executor: 'ParallelExecutor',
) -> bool:
    """Run all iterations of a single ParallelFor task.

    Like the backend's DAG driver, it first resolves the loop's inputs,
    so an input that its body uses fails the loop even without
    iterations. It then resolves the iterator's items from IOStore,
    materializes an iteration task spec per item, executes them in
    parallel, and writes aggregated outputs back to IOStore under the
    loop task name so downstream Collected consumers can read them. Like
    the backend, it records the loop as FAILED, SKIPPED when it has no
    iterations, or SUCCEEDED.

    Returns True if the parallel_for failed and the caller should
    propagate failure; False otherwise.
    """
    iterator = task_spec.WhichOneof('iterator')
    artifact_item_input = None

    def fail(message: str) -> bool:
        logging.error(message)
        io_store.put_task_status(task_name, 'FAILED')
        fail_stack.append(task_name)
        return True

    task_arguments = _resolve_group_arguments(
        task_name, task_spec, components, io_store
    )
    if task_arguments is None:
        io_store.put_task_status(task_name, 'FAILED')
        fail_stack.append(task_name)
        return True

    if iterator == 'parameter_iterator':
        try:
            items = OrchestratorUtils._iterable_loop_items(
                _parameter_loop_items(task_spec, io_store, task_arguments)
            )
        except (ValueError, KeyError, IndexError, TypeError) as e:
            return fail(f'Failed to get loop items for task {task_name}: {e}')
        parallelism_limit = 0
        if task_spec.HasField('iterator_policy'):
            parallelism_limit = task_spec.iterator_policy.parallelism_limit
    elif iterator == 'artifact_iterator':
        try:
            items, artifact_item_input, parallelism_limit = (
                task_spec_utils.get_artifact_iterator_items(
                    task_spec, io_store, task_name
                )
            )
        except ValueError as e:
            return fail(
                f'Failed to get artifact iterator items for task '
                f'{task_name}: {e}'
            )
    else:
        return fail(f'Unknown iterator type for task {task_name}: {iterator}')

    loop_tasks = []
    for i, item in enumerate(items):
        iteration_task_name = f'{task_name}-iteration-{i}'
        if iterator == 'artifact_iterator':
            iteration_task_spec = (
                task_spec_utils.create_artifact_loop_iteration_task_spec(
                    task_spec, i, artifact_item_input
                )
            )
            iteration_key = f'{artifact_item_input}-iteration-{i}'
            io_store.put_parent_input(iteration_key, item)
        else:
            iteration_task_spec = (
                task_spec_utils.create_parameter_loop_iteration_task_spec(
                    task_spec, item, task_name
                )
            )
        loop_tasks.append((iteration_task_name, iteration_task_spec))

    if not loop_tasks:
        # The backend skips a loop without iterations, and its collected
        # outputs are empty lists.
        loop_outputs = components[
            task_spec.component_ref.name
        ].output_definitions
        for output_key in [*loop_outputs.parameters, *loop_outputs.artifacts]:
            io_store.put_task_output(task_name, output_key, [])
        io_store.put_task_status(task_name, 'SKIPPED')
        return False

    parallel_outputs, parallel_status = (
        parallel_executor.execute_parallel_tasks(
            tasks=loop_tasks,
            pipeline_resource_name=pipeline_resource_name,
            components=components,
            executors=executors,
            io_store=io_store,
            pipeline_root=pipeline_root,
            runner=runner,
            unique_pipeline_id=unique_pipeline_id,
            fail_stack=fail_stack,
            parallelism_limit=parallelism_limit,
        )
    )

    # Collect each output from the iterations that produced it, in iteration
    # order, and publish it under the loop task's name so that downstream
    # dsl.Collected consumers resolve via IOStore. A failed loop keeps them
    # too, since the backend propagates each output when its producer
    # succeeds.
    collected_outputs: Dict[str, List[Any]] = {}
    for iteration_task_name, _ in loop_tasks:
        for output_key, output_value in parallel_outputs.get(
            iteration_task_name, {}
        ).items():
            collected_outputs.setdefault(output_key, []).append(output_value)
    for output_key, values in collected_outputs.items():
        io_store.put_task_output(task_name, output_key, values)

    if parallel_status == status.Status.FAILURE:
        io_store.put_task_status(task_name, 'FAILED')
        return True

    io_store.put_task_status(task_name, 'SUCCEEDED')
    return False


def run_enhanced_dag(
    pipeline_resource_name: str,
    dag_component_spec: pipeline_spec_pb2.ComponentSpec,
    executors: Dict[
        str, pipeline_spec_pb2.PipelineDeploymentConfig.ExecutorSpec
    ],
    components: Dict[str, pipeline_spec_pb2.ComponentSpec],
    dag_arguments: Dict[str, Any],
    pipeline_root: str,
    runner: config.LocalRunnerType,
    unique_pipeline_id: str,
    fail_stack: List[str],
    parent_io_store: 'io.IOStore' = None,
) -> Tuple[Outputs, status.Status]:
    """Enhanced DAG runner with support for dsl.Condition and dsl.ParallelFor.

    This is an enhanced version of dag_orchestrator.run_dag that
    supports control flow features like conditions and parallel loops. A
    failed DAG returns the outputs that its children produced.
    """
    io_store = OrchestratorUtils.make_dag_io_store(
        dag_arguments=dag_arguments,
        dag_inputs_spec=dag_component_spec.input_definitions,
        parent_io_store=parent_io_store,
    )

    dag_spec = dag_component_spec.dag

    # Classify every task by control-flow kind. Exit tasks are separated out
    # because they must run AFTER every other task regardless of success /
    # failure. All other tasks (regular, condition, parallel_for) share a
    # single topological order over the full body, so that cross-kind
    # dependencies (e.g. a regular task consuming dsl.Collected output from a
    # parallel_for) are honored.
    #
    # ExitHandler tasks and ignore_upstream_failure() tasks BOTH compile to
    # trigger_policy.strategy == ALL_UPSTREAM_TASKS_COMPLETED. The
    # discriminator is that a real exit task takes a PipelineTaskFinalStatus
    # input; ignore_upstream_failure() tasks do not. Only true exit tasks go
    # into the exit phase — ignore_upstream_failure() tasks stay in the body
    # and are honored by the dependency-failure check below.
    TRIGGER_STRATEGY = (
        pipeline_spec_pb2.PipelineTaskSpec.TriggerPolicy.TriggerStrategy
    )

    task_kinds: Dict[str, TaskKind] = {}
    exit_tasks: List[Tuple[str, pipeline_spec_pb2.PipelineTaskSpec]] = []
    body_tasks: Dict[str, pipeline_spec_pb2.PipelineTaskSpec] = {}

    for task_name, task_spec in dag_spec.tasks.items():
        if (
            task_spec.trigger_policy.strategy
            == TRIGGER_STRATEGY.ALL_UPSTREAM_TASKS_COMPLETED
            and _has_task_final_status_input(task_spec)
        ):
            task_kinds[task_name] = TaskKind.EXIT
            exit_tasks.append((task_name, task_spec))
        elif task_spec.trigger_policy.condition:
            task_kinds[task_name] = TaskKind.CONDITION
            body_tasks[task_name] = task_spec
        elif task_spec.WhichOneof('iterator') and _has_valid_iterator(
            task_spec
        ):
            task_kinds[task_name] = TaskKind.PARALLEL_FOR
            body_tasks[task_name] = task_spec
        else:
            task_kinds[task_name] = TaskKind.REGULAR
            body_tasks[task_name] = task_spec

    # Track overall body status for exit handler support, plus the set of
    # task names that have failed (or were skipped because their upstream
    # failed). failed_tasks feeds the dependency-failure gating below.
    body_failed = False
    failed_tasks: Set[str] = set()

    condition_evaluator = ConditionEvaluator()
    parallel_executor = ParallelExecutor()

    if body_tasks:
        sorted_body_tasks = graph_utils.topological_sort_tasks(body_tasks)

        while sorted_body_tasks:
            task_name = sorted_body_tasks.pop()
            task_spec = body_tasks[task_name]
            kind = task_kinds[task_name]

            # Dependency-failure gating. A task whose upstream failed is
            # skipped unless it explicitly opts in to running on completion
            # (ignore_upstream_failure → ALL_UPSTREAM_TASKS_COMPLETED).
            failed_deps = [
                dep for dep in task_spec.dependent_tasks if dep in failed_tasks
            ]
            if failed_deps and (
                task_spec.trigger_policy.strategy
                != TRIGGER_STRATEGY.ALL_UPSTREAM_TASKS_COMPLETED
            ):
                logging.info(
                    f'Skipping task {task_name}: upstream task(s) '
                    f'{sorted(failed_deps)} failed.'
                )
                failed_tasks.add(task_name)
                io_store.put_task_status(task_name, 'FAILED')
                body_failed = True
                continue

            if kind == TaskKind.REGULAR:
                outputs, task_status = execute_task(
                    task_name=task_name,
                    task_spec=task_spec,
                    pipeline_resource_name=pipeline_resource_name,
                    components=components,
                    executors=executors,
                    io_store=io_store,
                    pipeline_root=pipeline_root,
                    runner=runner,
                    unique_pipeline_id=unique_pipeline_id,
                    fail_stack=fail_stack,
                )

                status_str = (
                    'SUCCEEDED'
                    if task_status == status.Status.SUCCESS
                    else 'FAILED'
                )
                io_store.put_task_status(task_name, status_str)
                # A failed DAG task keeps the outputs its children produced.
                for key, output in outputs.items():
                    io_store.put_task_output(task_name, key, output)

                if task_status == status.Status.FAILURE:
                    fail_stack.append(task_name)
                    failed_tasks.add(task_name)
                    body_failed = True
                    continue

            elif kind == TaskKind.CONDITION:
                result = _run_condition_task(
                    task_name=task_name,
                    task_spec=task_spec,
                    condition_evaluator=condition_evaluator,
                    pipeline_resource_name=pipeline_resource_name,
                    components=components,
                    executors=executors,
                    io_store=io_store,
                    pipeline_root=pipeline_root,
                    runner=runner,
                    unique_pipeline_id=unique_pipeline_id,
                    fail_stack=fail_stack,
                )
                if result is None:
                    io_store.put_task_status(task_name, 'SKIPPED')
                    continue
                outputs, task_status = result

                status_str = (
                    'SUCCEEDED'
                    if task_status == status.Status.SUCCESS
                    else 'FAILED'
                )
                io_store.put_task_status(task_name, status_str)
                for key, output in outputs.items():
                    io_store.put_task_output(task_name, key, output)

                if task_status == status.Status.FAILURE:
                    fail_stack.append(task_name)
                    failed_tasks.add(task_name)
                    body_failed = True
                    continue

            elif kind == TaskKind.PARALLEL_FOR:
                parallel_for_failed = _run_parallel_for_task(
                    task_name=task_name,
                    task_spec=task_spec,
                    pipeline_resource_name=pipeline_resource_name,
                    components=components,
                    executors=executors,
                    io_store=io_store,
                    pipeline_root=pipeline_root,
                    runner=runner,
                    unique_pipeline_id=unique_pipeline_id,
                    fail_stack=fail_stack,
                    parallel_executor=parallel_executor,
                )

                if parallel_for_failed:
                    failed_tasks.add(task_name)
                    body_failed = True

    # Execute exit tasks after all body tasks, regardless of body success or
    # failure. An exit task failure propagates to the overall DAG status so
    # callers see pipeline-level FAILURE even when the body succeeded.
    exit_failed = False
    for task_name, task_spec in exit_tasks:
        outputs, task_status = execute_task(
            task_name=task_name,
            task_spec=task_spec,
            pipeline_resource_name=pipeline_resource_name,
            components=components,
            executors=executors,
            io_store=io_store,
            pipeline_root=pipeline_root,
            runner=runner,
            unique_pipeline_id=unique_pipeline_id,
            fail_stack=fail_stack,
        )

        status_str = (
            'SUCCEEDED' if task_status == status.Status.SUCCESS else 'FAILED'
        )
        io_store.put_task_status(task_name, status_str)
        for key, output in outputs.items():
            io_store.put_task_output(task_name, key, output)

        if task_status == status.Status.FAILURE:
            fail_stack.append(task_name)
            exit_failed = True

    if body_failed or exit_failed:
        # Like the backend, a failed DAG keeps the outputs its children
        # produced.
        return (
            OrchestratorUtils.get_available_dag_outputs(
                dag_outputs_spec=dag_component_spec.dag.outputs,
                io_store=io_store,
            ),
            status.Status.FAILURE,
        )

    # Get DAG outputs
    dag_outputs = OrchestratorUtils.get_dag_outputs(
        dag_outputs_spec=dag_component_spec.dag.outputs,
        io_store=io_store,
    )

    return dag_outputs, status.Status.SUCCESS


def execute_task(
    task_name: str,
    task_spec: pipeline_spec_pb2.PipelineTaskSpec,
    pipeline_resource_name: str,
    components: Dict[str, pipeline_spec_pb2.ComponentSpec],
    executors: Dict[
        str, pipeline_spec_pb2.PipelineDeploymentConfig.ExecutorSpec
    ],
    io_store: io.IOStore,
    pipeline_root: str,
    runner: config.LocalRunnerType,
    unique_pipeline_id: str,
    fail_stack: List[str],
    dag_arguments: Optional[Dict[str, Any]] = None,
) -> Tuple[Outputs, status.Status]:
    """Execute a single task.

    Args:
        dag_arguments: The arguments of a DAG task whose inputs were
            already resolved. They are resolved here when None, and a
            container task always resolves its own.
    """
    component_name = task_spec.component_ref.name
    component_spec = components[component_name]
    implementation = component_spec.WhichOneof('implementation')

    if implementation == 'dag':
        if dag_arguments is None:
            try:
                dag_arguments = task_spec_utils.build_nested_dag_arguments(
                    task_name=task_name,
                    task_spec=task_spec,
                    component_spec=component_spec,
                    io_store=io_store,
                )
            except task_executor.INPUT_RESOLUTION_ERRORS as e:
                return task_executor.fail_input_resolution(task_name, e)
        nested_resource_name = (
            task_spec_utils.get_nested_pipeline_resource_name(
                task_name=task_name,
                pipeline_resource_name=pipeline_resource_name,
            )
        )

        return run_enhanced_dag(
            pipeline_resource_name=nested_resource_name,
            dag_component_spec=component_spec,
            components=components,
            executors=executors,
            dag_arguments=dag_arguments,
            pipeline_root=pipeline_root,
            runner=runner,
            unique_pipeline_id=unique_pipeline_id,
            fail_stack=fail_stack,
            parent_io_store=io_store,
        )

    else:
        return task_executor.execute_single_task(
            task_name=task_name,
            task_spec=task_spec,
            pipeline_resource_name=pipeline_resource_name,
            components=components,
            executors=executors,
            io_store=io_store,
            pipeline_root=pipeline_root,
            runner=runner,
            unique_pipeline_id=unique_pipeline_id,
            fail_stack=fail_stack,
        )
