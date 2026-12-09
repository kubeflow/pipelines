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
"""Forwards ``kfp local`` to the optional kfp-local package.

The server and UI that run Kubeflow Pipelines without Kubernetes ship
in a separate distribution, so that the SDK stays small. This module
is unrelated to ``kfp.local``, which runs components in-process.
"""

import importlib
import sys

import click

# The contract version between this command and ``kfp_local.cli.main``.
_CLI_PROTOCOL = 1

# The package is not published yet, and the name is not settled: the
# "kfp-local" on PyPI today is an unrelated project. Until it is, the only
# package that works with this command is one built from the same sources.
_HOW_TO_INSTALL = (
    'It is not published yet. Do not install "kfp-local" from PyPI: that is '
    'a different project. Build the package from the checkout of '
    'kubeflow/pipelines this SDK comes from, and install both from '
    'there:\n\n'
    '    python local/build.py\n'
    '    pip install local/dist/kfp_local-*.whl ./sdk/python\n\n'
    'See local/README.md in that checkout.\n'
)

_NOT_INSTALLED = (
    'Running Kubeflow Pipelines locally needs the kfp-local package of '
    'Kubeflow Pipelines, which is not installed.\n\n' + _HOW_TO_INSTALL
)


@click.command(
    name='local',
    # Everything after "local" belongs to kfp-local, including --help.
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

    Commands: ui, server, env. Requires the kfp-local package.
    """
    try:
        package = importlib.import_module('kfp_local')
        cli = importlib.import_module('kfp_local.cli')
    except ImportError:
        click.echo(_NOT_INSTALLED, err=True)
        sys.exit(1)
    protocol = getattr(package, 'CLI_PROTOCOL', None)
    if protocol != _CLI_PROTOCOL:
        click.echo(
            f'The installed kfp-local {getattr(package, "__version__", "")} '
            'does not work with this version of kfp: the two must come '
            'from the same sources.\n\n' + _HOW_TO_INSTALL,
            err=True,
        )
        sys.exit(1)
    cli.main(list(args), prog_name='kfp local')
