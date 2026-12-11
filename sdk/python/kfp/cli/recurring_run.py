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

import copy
import socket
import time
from typing import List, Optional, Tuple

import click
import urllib3

from kfp import client
from kfp.cli import output
from kfp.cli.utils import parsing
from kfp.server_api import (
    ReconciliationState,
    RecurringRunServiceApi,
    V2RecurringRun,
    V2RecurringRunStatus,
    rest,
)
from kfp.server_api.exceptions import ApiException


@click.group()
def recurring_run():
    """Manage recurring run resources."""


either_option_required = (
    'Either --experiment-id or --experiment-name is required.'
)


@recurring_run.command()
@click.option(
    '--catchup/--no-catchup',
    type=bool,
    help=parsing.get_param_descr(
        client.Client.create_recurring_run, 'no_catchup'
    ),
)
@click.option(
    '--cron-expression',
    help=parsing.get_param_descr(
        client.Client.create_recurring_run, 'cron_expression'
    ),
)
@click.option(
    '--description',
    help=parsing.get_param_descr(
        client.Client.create_recurring_run, 'description'
    ),
)
@click.option(
    '--enable-caching/--disable-caching',
    type=bool,
    default=None,
    help=parsing.get_param_descr(
        client.Client.create_recurring_run, 'enable_caching'
    ),
)
@click.option(
    '--enabled/--disabled',
    type=bool,
    help=parsing.get_param_descr(client.Client.create_recurring_run, 'enabled'),
)
@click.option(
    '--end-time',
    help=parsing.get_param_descr(
        client.Client.create_recurring_run, 'end_time'
    ),
)
@click.option(
    '--experiment-id',
    help=parsing.get_param_descr(
        client.Client.create_recurring_run, 'experiment_id'
    )
    + ' '
    + either_option_required,
)
@click.option(
    '--experiment-name',
    help='The name of the experiment to create the recurring run under.'
    + ' '
    + either_option_required,
)
@click.option(
    '--job-name',
    help=parsing.get_param_descr(
        client.Client.create_recurring_run, 'job_name'
    ),
)
@click.option(
    '--interval-second',
    help=parsing.get_param_descr(
        client.Client.create_recurring_run, 'interval_second'
    ),
)
@click.option(
    '--max-concurrency',
    type=int,
    default=1,
    help=parsing.get_param_descr(
        client.Client.create_recurring_run, 'max_concurrency'
    ),
)
@click.option(
    '--pipeline-id',
    help=parsing.get_param_descr(
        client.Client.create_recurring_run, 'pipeline_id'
    ),
)
@click.option(
    '--pipeline-package-path',
    type=click.Path(exists=True, dir_okay=False),
    help=parsing.get_param_descr(
        client.Client.create_recurring_run, 'pipeline_package_path'
    ),
)
@click.option(
    '--start-time',
    help=parsing.get_param_descr(
        client.Client.create_recurring_run, 'start_time'
    ),
)
@click.option('--version-id', help='The id of a pipeline version.')
@click.argument('args', nargs=-1)
@click.pass_context
def create(
    ctx: click.Context,
    job_name: str,
    experiment_id: Optional[str] = None,
    experiment_name: Optional[str] = None,
    catchup: Optional[bool] = None,
    cron_expression: Optional[str] = None,
    enabled: Optional[bool] = None,
    description: Optional[str] = None,
    enable_caching: Optional[bool] = None,
    end_time: Optional[str] = None,
    interval_second: Optional[int] = None,
    max_concurrency: Optional[int] = None,
    pipeline_package_path: Optional[str] = None,
    pipeline_id: Optional[str] = None,
    start_time: Optional[str] = None,
    version_id: Optional[str] = None,
    args: Optional[List[str]] = None,
):
    """Create a recurring run."""
    client_obj: client.Client = ctx.obj['client']
    output_format = ctx.obj['output']

    if enable_caching is not None:
        click.echo(
            '--enable-caching and --disable-caching options are not yet supported.'
        )
        enable_caching = None

    if (interval_second is None) == (cron_expression is None):
        raise ValueError(
            'Either of --interval-second or --cron-expression options is required.'
        )

    if (experiment_id is None) == (experiment_name is None):
        raise ValueError(either_option_required)
    if not experiment_id:
        experiment = client_obj.create_experiment(experiment_name)
        experiment_id = experiment.experiment_id

    # Ensure we only split on the first equals char so the value can contain
    # equals signs too.
    split_args: List = [arg.split('=', 1) for arg in args or []]
    params: Dict[str, Any] = dict(split_args)
    recurring_run = client_obj.create_recurring_run(
        cron_expression=cron_expression,
        description=description,
        enabled=enabled,
        enable_caching=enable_caching,
        end_time=end_time,
        experiment_id=experiment_id,
        interval_second=interval_second,
        job_name=job_name,
        max_concurrency=max_concurrency,
        no_catchup=not catchup,
        params=params,
        pipeline_package_path=pipeline_package_path,
        pipeline_id=pipeline_id,
        start_time=start_time,
        version_id=version_id,
    )
    output.print_output(
        recurring_run,
        output.ModelType.RECURRING_RUN,
        output_format,
    )


@recurring_run.command()
@click.option(
    '-e',
    '--experiment-id',
    help=parsing.get_param_descr(
        client.Client.list_recurring_runs, 'experiment_id'
    ),
)
@click.option(
    '--page-token',
    default='',
    help=parsing.get_param_descr(
        client.Client.list_recurring_runs, 'page_token'
    ),
)
@click.option(
    '-m',
    '--max-size',
    default=100,
    help=parsing.get_param_descr(
        client.Client.list_recurring_runs, 'page_size'
    ),
)
@click.option(
    '--sort-by',
    default='created_at desc',
    help=parsing.get_param_descr(client.Client.list_recurring_runs, 'sort_by'),
)
@click.option(
    '--filter',
    help=parsing.get_param_descr(client.Client.list_recurring_runs, 'filter'),
)
@click.pass_context
def list(
    ctx: click.Context,
    experiment_id: str,
    page_token: str,
    max_size: int,
    sort_by: str,
    filter: str,
):
    """List recurring runs."""
    client_obj: client.Client = ctx.obj['client']
    output_format = ctx.obj['output']

    response = client_obj.list_recurring_runs(
        experiment_id=experiment_id,
        page_token=page_token,
        page_size=max_size,
        sort_by=sort_by,
        filter=filter,
    )
    output.print_output(
        response.recurring_runs or [],
        output.ModelType.RECURRING_RUN,
        output_format,
    )


@recurring_run.command()
@click.argument('recurring-run-id')
@click.pass_context
def get(ctx: click.Context, recurring_run_id: str):
    """Get information about a recurring run."""
    client_obj: client.Client = ctx.obj['client']
    output_format = ctx.obj['output']

    recurring_run = client_obj.get_recurring_run(recurring_run_id)
    output.print_output(
        recurring_run,
        output.ModelType.RECURRING_RUN,
        output_format,
    )


@recurring_run.command()
@click.argument('recurring-run-id')
@click.pass_context
def delete(ctx: click.Context, recurring_run_id: str):
    """Delete a recurring run."""
    client_obj: client.Client = ctx.obj['client']
    output_format = ctx.obj['output']
    confirmation = f'Are you sure you want to delete job {recurring_run_id}?'
    if not click.confirm(confirmation):
        return
    client_obj.delete_recurring_run(recurring_run_id)
    output.print_deleted_text('recurring_run', recurring_run_id, output_format)


def _is_transient_poll_error(exc: Exception) -> bool:
    """Returns True for transient API or transport errors during polling."""
    if isinstance(exc, ApiException):
        return exc.status in (408, 429) or (
            isinstance(exc.status, int) and exc.status >= 500
        )
    return isinstance(
        exc,
        (
            urllib3.exceptions.HTTPError,
            ConnectionError,
            TimeoutError,
            socket.timeout,
        ),
    )


def _is_timeout_error(exc: Optional[BaseException]) -> bool:
    """Returns True when exc or a wrapped cause is a timeout error."""
    seen = set()
    current = exc
    while current is not None and id(current) not in seen:
        seen.add(id(current))
        if isinstance(
            current,
            (TimeoutError, socket.timeout, urllib3.exceptions.TimeoutError),
        ):
            return True
        if isinstance(current, ApiException) and current.status == 408:
            return True
        current = (
            getattr(current, 'reason', None)
            or getattr(current, '__cause__', None)
            or getattr(current, '__context__', None)
        )
    return False


def _parse_retry_after_seconds(exc: Exception) -> Optional[float]:
    """Extracts a non-negative Retry-After delay in seconds if present."""
    headers = getattr(exc, 'headers', None)
    if not headers or not hasattr(headers, 'get'):
        return None
    raw_value = headers.get('Retry-After')
    if raw_value is None:
        raw_value = headers.get('retry-after')
    if raw_value is None:
        return None
    try:
        return max(
            0.0,
            float(urllib3.util.retry.Retry().parse_retry_after(str(raw_value))),
        )
    except Exception:
        return None


def _build_no_retry_recurring_run_api(
    client_obj: client.Client,
) -> Tuple[RecurringRunServiceApi, rest.RESTClientObject]:
    """Builds a polling-scoped API client with automatic retries disabled."""
    orig_api_client = client_obj._recurring_run_api.api_client
    poll_config = copy.copy(orig_api_client.configuration)
    poll_config.retries = False
    poll_api_client = copy.copy(orig_api_client)
    poll_api_client.configuration = poll_config
    poll_api_client.rest_client = rest.RESTClientObject(poll_config)
    return RecurringRunServiceApi(poll_api_client), poll_api_client.rest_client


def _wait_for_recurring_run_status(
    client_obj: client.Client,
    recurring_run_id: str,
    target_status: str,
    timeout: int = 60,
    sleep_interval: float = 1.0,
    max_attempt_timeout: float = 2.0,
) -> V2RecurringRun:
    """Waits for recurring run reconciliation to reach target_status."""
    deadline = time.monotonic() + timeout
    last_state: Optional[str] = None
    last_observed_status: Optional[str] = None
    last_desired_generation: Optional[str] = None
    last_observed_generation: Optional[str] = None
    last_error: Optional[Exception] = None
    attempt = 0
    attempt_timeout_cap = max_attempt_timeout

    def _timeout_error(
        cause: Optional[Exception] = None,
        detail: Optional[str] = None,
    ) -> TimeoutError:
        msg = (
            f'Timed out after {timeout} seconds waiting for recurring run '
            f'{recurring_run_id} to reconcile to '
            f"'{target_status}' "
            '(the toggle request was already submitted).'
        )
        if detail is not None:
            msg += f' {detail}'
        if last_state is not None or last_observed_status is not None:
            state_part = last_state if last_state is not None else 'unknown'
            status_part = (
                last_observed_status
                if last_observed_status is not None
                else 'unknown'
            )
            msg += (
                f" Last reconciliation state: '{state_part}', "
                f"observed status: '{status_part}'"
            )
            if (
                last_desired_generation is not None
                or last_observed_generation is not None
            ):
                obs = (
                    last_observed_generation
                    if last_observed_generation is not None
                    else '?'
                )
                des = (
                    last_desired_generation
                    if last_desired_generation is not None
                    else '?'
                )
                msg += f' (generation {obs}/{des})'
            msg += '.'
        if cause is not None:
            msg += f' Last error: {cause}'
        return TimeoutError(msg)

    poll_api, poll_rest_client = _build_no_retry_recurring_run_api(client_obj)
    try:
        while True:
            remaining = deadline - time.monotonic()
            if attempt > 0 and remaining <= 0:
                err = _timeout_error(last_error)
                if last_error is not None:
                    raise err from last_error
                raise err

            attempt_timeout = (
                max(0.001, min(attempt_timeout_cap, remaining))
                if timeout > 0
                else max(0.001, min(max_attempt_timeout, 1.0))
            )
            attempt += 1
            attempt_start = time.monotonic()

            try:
                recurring_run = (
                    poll_api.recurring_run_service_get_recurring_run(
                        recurring_run_id=recurring_run_id,
                        _request_timeout=(attempt_timeout, attempt_timeout),
                    )
                )
            except Exception as e:
                if not _is_transient_poll_error(e):
                    if isinstance(e, ApiException):
                        click.echo(
                            f'Note: the toggle request for recurring run '
                            f'{recurring_run_id} was already accepted before '
                            'polling failed.',
                            err=True,
                        )
                    raise
                attempt_elapsed = time.monotonic() - attempt_start
                is_timeout_exc = _is_timeout_error(e)
                if is_timeout_exc and timeout > 0:
                    attempt_timeout_cap *= 2.0
                last_error = e
                remaining = deadline - time.monotonic()
                retry_after = _parse_retry_after_seconds(e)
                if retry_after is not None and retry_after > remaining:
                    raise _timeout_error(
                        e,
                        detail=(
                            f'Retry-After delay ({retry_after:.1f}s) exceeds '
                            f'remaining polling budget ({max(0.0, remaining):.1f}s).'
                        ),
                    ) from e
                if remaining <= 0 or (remaining <= 0.05 and is_timeout_exc):
                    raise _timeout_error(e) from e
                if (
                    is_timeout_exc
                    and retry_after is None
                    and attempt_elapsed >= sleep_interval
                ):
                    continue
                delay = (
                    max(sleep_interval, retry_after)
                    if retry_after is not None
                    else sleep_interval
                )
                time.sleep(min(delay, remaining))
                continue

            last_error = None

            # Check deadline before accepting response when timeout > 0 so a late
            # response arriving after the deadline is not accepted as successful.
            if timeout > 0 and time.monotonic() >= deadline:
                raise _timeout_error(
                    detail='A response arrived after the polling deadline.'
                )

            error = getattr(recurring_run, 'error', None)
            if error:
                raise RuntimeError(
                    f'Recurring run {recurring_run_id} entered an error state: {error}'
                )

            reconciliation = getattr(recurring_run, 'reconciliation', None)
            if reconciliation is None:
                raise RuntimeError(
                    f'Server does not expose recurring run reconciliation state '
                    f'for {recurring_run_id}; --wait requires a backend that '
                    'supports controller-observed reconciliation (the toggle '
                    'request was already submitted). Upgrade the backend or '
                    'omit --wait.'
                )

            state = getattr(reconciliation, 'state', None)
            observed_status = getattr(reconciliation, 'observed_status', None)
            desired_generation = getattr(
                reconciliation, 'desired_generation', None
            )
            observed_generation = getattr(
                reconciliation, 'observed_generation', None
            )
            last_state = str(state) if state is not None else None
            last_observed_status = (
                str(observed_status) if observed_status is not None else None
            )
            last_desired_generation = (
                str(desired_generation)
                if desired_generation is not None
                else None
            )
            last_observed_generation = (
                str(observed_generation)
                if observed_generation is not None
                else None
            )

            generations_reconciled = True
            if (
                desired_generation is not None
                and observed_generation is not None
            ):
                try:
                    generations_reconciled = int(observed_generation) >= int(
                        desired_generation
                    )
                except (TypeError, ValueError):
                    generations_reconciled = False

            if (
                state is not None
                and str(state).upper() == ReconciliationState.RECONCILED
                and observed_status is not None
                and str(observed_status).upper() == target_status.upper()
                and generations_reconciled
            ):
                return recurring_run

            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise _timeout_error()

            time.sleep(min(sleep_interval, remaining))
    finally:
        poll_rest_client.pool_manager.clear()


def _set_recurring_run_enabled(
    ctx: click.Context,
    recurring_run_id: str,
    mutate_method: str,
    target_status: str,
    wait: bool,
    timeout: int,
) -> None:
    """Validates wait options, toggles a recurring run, and prints output."""
    if timeout < 0:
        raise click.BadParameter(
            '--timeout cannot be negative.', param_hint='--timeout'
        )
    if (
        not wait
        and ctx.get_parameter_source('timeout')
        == click.core.ParameterSource.COMMANDLINE
    ):
        raise click.UsageError('--timeout requires --wait.', ctx=ctx)

    client_obj: client.Client = ctx.obj['client']
    output_format = ctx.obj['output']

    getattr(client_obj, mutate_method)(recurring_run_id=recurring_run_id)
    if wait:
        recurring_run = _wait_for_recurring_run_status(
            client_obj=client_obj,
            recurring_run_id=recurring_run_id,
            target_status=target_status,
            timeout=timeout,
        )
    else:
        recurring_run = client_obj.get_recurring_run(
            recurring_run_id=recurring_run_id
        )
    output.print_output(
        recurring_run,
        output.ModelType.RECURRING_RUN,
        output_format,
    )


@recurring_run.command()
@click.argument('recurring-run-id')
@click.option(
    '-w',
    '--wait',
    is_flag=True,
    default=False,
    help=(
        'Poll recurring_run.reconciliation until state is RECONCILED and '
        'observed_status reaches ENABLED within the --timeout polling budget '
        '(confirms controller reconciliation; fails fast on older servers '
        'without reconciliation state; an in-flight request may finish after '
        'the budget expires).'
    ),
)
@click.option(
    '-t',
    '--timeout',
    type=int,
    default=60,
    show_default=True,
    help=(
        'Polling budget in seconds when --wait is specified (first poll uses '
        'a 2s attempt cap for fast stall recovery before escalating; 0 checks '
        'current status once with a 1s cap).'
    ),
)
@click.pass_context
def enable(
    ctx: click.Context,
    recurring_run_id: str,
    wait: bool = False,
    timeout: int = 60,
) -> None:
    """Enable a recurring run."""
    _set_recurring_run_enabled(
        ctx=ctx,
        recurring_run_id=recurring_run_id,
        mutate_method='enable_recurring_run',
        target_status=V2RecurringRunStatus.ENABLED,
        wait=wait,
        timeout=timeout,
    )


@recurring_run.command()
@click.argument('recurring-run-id')
@click.option(
    '-w',
    '--wait',
    is_flag=True,
    default=False,
    help=(
        'Poll recurring_run.reconciliation until state is RECONCILED and '
        'observed_status reaches DISABLED within the --timeout polling budget '
        '(confirms controller reconciliation; fails fast on older servers '
        'without reconciliation state; an in-flight request may finish after '
        'the budget expires).'
    ),
)
@click.option(
    '-t',
    '--timeout',
    type=int,
    default=60,
    show_default=True,
    help=(
        'Polling budget in seconds when --wait is specified (first poll uses '
        'a 2s attempt cap for fast stall recovery before escalating; 0 checks '
        'current status once with a 1s cap).'
    ),
)
@click.pass_context
def disable(
    ctx: click.Context,
    recurring_run_id: str,
    wait: bool = False,
    timeout: int = 60,
) -> None:
    """Disable a recurring run."""
    _set_recurring_run_enabled(
        ctx=ctx,
        recurring_run_id=recurring_run_id,
        mutate_method='disable_recurring_run',
        target_status=V2RecurringRunStatus.DISABLED,
        wait=wait,
        timeout=timeout,
    )
