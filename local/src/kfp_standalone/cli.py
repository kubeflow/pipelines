# Copyright 2026 The Kubeflow Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#      https://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
"""The ``kfp local`` commands."""

import shlex
import sys
from typing import Callable, Optional, ParamSpec, Sequence

import click

import kfp_standalone
from kfp_standalone import instance, runtime

_DATA_DIR_HELP = (
    'Directory for the database, artifacts and logs. Defaults '
    'to $XDG_DATA_HOME/kfp-local, or ~/.local/share/kfp-local.'
)
_WHICH_HELP = (
    'Data directory of the installation to address. Not needed when only '
    'one is running.'
)

# The parameters of a command body, which _run passes on to it.
_Arguments = ParamSpec('_Arguments')

# A port a server can listen on. Zero would have the server pick one that
# the launcher does not learn; leaving the option out picks a free one.
_PORT = click.IntRange(1, 65535)


def _run(
    function: Callable[_Arguments, int],
    *args: _Arguments.args,
    **kwargs: _Arguments.kwargs,
) -> None:
    """Runs a command body, reporting user-facing errors without a trace."""
    try:
        sys.exit(function(*args, **kwargs))
    except instance.InstanceError as error:
        click.echo(f'Error: {error}', err=True)
        sys.exit(1)


_EXECUTOR_OPTION = click.option(
    '--executor',
    type=click.Choice(runtime.EXECUTORS),
    default=runtime.DEFAULT_EXECUTOR,
    show_default=True,
    help='How tasks run. docker runs every component in its container image. '
    'subprocess needs no Docker: it runs lightweight Python components as '
    'processes on this machine, each in a new virtual environment, and '
    'rejects pipelines with other components.',
)


@click.group(name='local')
@click.version_option(version=kfp_standalone.__version__, prog_name='kfp local')
def local() -> None:
    """Run Kubeflow Pipelines on this machine, without Kubernetes.

    Pipelines run as Docker containers, or with --executor subprocess as
    local Python processes. Runs, artifacts and logs are kept in a local
    directory and survive restarts.
    """


@local.command()
@click.option('--data-dir', default=None, help=_DATA_DIR_HELP)
@click.option(
    '--ui-port',
    type=_PORT,
    default=None,
    help=f'Port for the UI. [default: {runtime.DEFAULT_UI_PORT}, or '
    'a free port if it is taken]',
)
@click.option(
    '--api-port',
    type=_PORT,
    default=None,
    help=f'Port for the API. [default: {runtime.DEFAULT_API_PORT}, '
    'or a free port if it is taken]',
)
@click.option(
    '--rpc-port',
    type=_PORT,
    default=None,
    help='Port for the gRPC API. [default: '
    f'{runtime.DEFAULT_RPC_PORT}, or a free port if it is taken]',
)
@click.option(
    '--no-browser', is_flag=True, help='Do not open the UI in a browser.'
)
@_EXECUTOR_OPTION
def ui(
    data_dir: Optional[str],
    ui_port: Optional[int],
    api_port: Optional[int],
    rpc_port: Optional[int],
    no_browser: bool,
    executor: str,
) -> None:
    """Start the API server and the UI, and open the UI in a browser.

    Runs in the foreground; press Ctrl+C to stop. Needs Node.js, and
    Docker unless --executor subprocess is given.
    """
    _run(
        runtime.serve,
        runtime.Options(
            data_dir=data_dir,
            api_port=api_port,
            rpc_port=rpc_port,
            ui_port=ui_port,
            with_ui=True,
            open_browser=not no_browser,
            executor=executor,
        ),
    )


@local.command()
@click.option('--data-dir', default=None, help=_DATA_DIR_HELP)
@click.option(
    '--api-port',
    type=_PORT,
    default=None,
    help=f'Port for the API. [default: {runtime.DEFAULT_API_PORT}, '
    'or a free port if it is taken]',
)
@click.option(
    '--rpc-port',
    type=_PORT,
    default=None,
    help='Port for the gRPC API. [default: '
    f'{runtime.DEFAULT_RPC_PORT}, or a free port if it is taken]',
)
@_EXECUTOR_OPTION
def server(
    data_dir: Optional[str],
    api_port: Optional[int],
    rpc_port: Optional[int],
    executor: str,
) -> None:
    """Start the API server without the UI.

    Runs in the foreground; press Ctrl+C to stop. Needs no Node.js, and
    Docker only without --executor subprocess.
    """
    _run(
        runtime.serve,
        runtime.Options(
            data_dir=data_dir,
            api_port=api_port,
            rpc_port=rpc_port,
            with_ui=False,
            open_browser=False,
            executor=executor,
        ),
    )


def _env(data_dir: Optional[str]) -> int:
    running = instance.find_instance(data_dir)
    # Only shell commands go to standard output, so that the output can be
    # passed to eval unchanged.
    click.echo(
        f'export KF_PIPELINES_ENDPOINT={shlex.quote(running.api_endpoint)}'
    )
    if running.ui_endpoint:
        click.echo(
            'export KF_PIPELINES_UI_ENDPOINT='
            f'{shlex.quote(running.ui_endpoint)}'
        )
    else:
        # The shell may still have the UI of another installation, and the
        # SDK would link the runs of this one to it.
        click.echo('unset KF_PIPELINES_UI_ENDPOINT')
    return 0


@local.command()
@click.option('--data-dir', default=None, help=_WHICH_HELP)
def env(data_dir: Optional[str]) -> None:
    """Print shell commands that point the KFP SDK at the running server.

    \b
    Use it as:
      eval "$(kfp local env)"
    """
    _run(_env, data_dir)


def _gc(data_dir: Optional[str]) -> int:
    running = instance.find_instance(
        data_dir,
        start='Garbage is collected whenever one starts: start it with '
        '"kfp local ui" or "kfp local server".',
    )
    report = runtime.collect_garbage(running.api_endpoint)
    click.echo(
        f'Released {report["attempts"]} task attempts of '
        f'{len(report["settled"])} finished runs.'
    )
    for run_id in report['settled']:
        click.echo(f'  {run_id}')
    if report['kept']:
        click.echo(
            f'{len(report["kept"])} runs still hold resources:', err=True
        )
        for run_id, reason in sorted(report['kept'].items()):
            click.echo(f'  {run_id}: {reason}', err=True)
        return 1
    return 0


@local.command()
@click.option('--data-dir', default=None, help=_WHICH_HELP)
def gc(data_dir: Optional[str]) -> None:
    """Release what finished runs still hold.

    A run normally releases its containers, staged files and workspace
    when it ends. If that failed, for example because Docker was not
    reachable, this retries it. Runs keep their tasks, logs and
    artifacts; pending and running runs are not touched.
    """
    _run(_gc, data_dir)


def main(
    args: Optional[Sequence[str]] = None, prog_name: str = 'kfp local'
) -> None:
    """Runs the commands of ``kfp local``, which the SDK forwards here."""
    local.main(args=None if args is None else list(args), prog_name=prog_name)
