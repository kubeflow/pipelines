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
"""Forwards ``kfp local`` to the kfp-standalone package.

The server and UI that run Kubeflow Pipelines without Kubernetes are a
distribution of their own, which only the SDK's ``local`` extra installs
(``pip install "kfp[local]"``), so that the SDK stays small. This module
is unrelated to ``kfp.local``, which runs components from the caller's
program, as subprocesses or Docker containers, without a server.
"""

import importlib
import sys

import click

# The contract version between this command and ``kfp_standalone.cli.main``.
_CLI_PROTOCOL = 1

_HOW_TO_INSTALL = (
    'Install it with the SDK\'s "local" extra:\n\n'
    '    pip install "kfp[local]"\n\n'
    'In a checkout of kubeflow/pipelines, see local/README.md instead.\n'
)

_NOT_INSTALLED = (
    'Running Kubeflow Pipelines locally needs the server and the UI, which '
    'the SDK does not install by default.\n\n' + _HOW_TO_INSTALL
)


@click.command(
    name='local',
    # Everything after "local" belongs to kfp-standalone, including --help.
    context_settings={
        'ignore_unknown_options': True,
        'allow_extra_args': True,
        'help_option_names': [],
    },
    add_help_option=False,
)
@click.argument('args', nargs=-1, type=click.UNPROCESSED)
def local(args: tuple[str, ...]) -> None:
    """Run Kubeflow Pipelines on this machine, without Kubernetes.

    Commands: ui, server, env, gc. Needs the "local" extra:
    pip install "kfp[local]"
    """
    try:
        package = importlib.import_module('kfp_standalone')
        cli = importlib.import_module('kfp_standalone.cli')
    except ImportError:
        click.echo(_NOT_INSTALLED, err=True)
        sys.exit(1)
    protocol = getattr(package, 'CLI_PROTOCOL', None)
    if protocol != _CLI_PROTOCOL:
        click.echo(
            f'The installed kfp-standalone {getattr(package, "__version__", "")} '
            'does not work with this version of kfp. The two are released '
            'together and must be of the same version.\n\n' + _HOW_TO_INSTALL,
            err=True,
        )
        sys.exit(1)
    cli.main(list(args), prog_name='kfp local')
