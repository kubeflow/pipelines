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
"""Finds the kfp-local package and the installation it runs on this machine.

The server and UI that run Kubeflow Pipelines without Kubernetes are a
distribution of their own, which only the SDK's ``local`` extra installs
(``pip install "kfp[local]"``), so that the SDK stays small. The SDK
reaches it in two places: the ``kfp local`` command, and a client that is
given ``host='local'``. Both go through ``load``.

This module is unrelated to ``kfp.local``, which runs components from the
caller's program, as subprocesses or Docker containers, without a server.
"""

import importlib
import types
from typing import Optional, Tuple

# What a client is given as its host to connect to the installation that
# "kfp local ui" or "kfp local server" runs on this machine.
HOST = 'local'

# The version of the contract between the SDK and kfp-local: the arguments of
# ``kfp_local.cli.main``, and what ``kfp_local.instance.running_instances``
# returns.
_PROTOCOL = 1

HOW_TO_INSTALL = (
    'Install it with the SDK\'s "local" extra:\n\n'
    '    pip install "kfp[local]"\n\n'
    'In a checkout of kubeflow/pipelines, see local/README.md instead.\n'
)

_NOT_INSTALLED = (
    'Running Kubeflow Pipelines locally needs the server and the UI, which '
    'the SDK does not install by default.\n\n' + HOW_TO_INSTALL
)

_HOW_TO_START = 'Start one with "kfp local ui" or "kfp local server".'


class LocalInstallationError(Exception):
    """Why there is no local installation to use.

    Its text is for the user.
    """


def load() -> types.ModuleType:
    """Returns the kfp-local package that works with this SDK.

    Raises:
      LocalInstallationError: If kfp-local is not installed, or is not the
        version that is released with this SDK.
    """
    try:
        package = importlib.import_module('kfp_local')
    except ImportError:
        raise LocalInstallationError(_NOT_INSTALLED) from None
    except Exception:  # pylint: disable=broad-except
        # An installed package that cannot even be imported with this SDK is
        # one that does not work with it. See below.
        package = None
    # Checked before anything else of the package is imported. The name
    # kfp-local was used before, by an unrelated project whose releases (1.x)
    # were made for the v1 SDK: such a package is not this one, and its
    # modules are not to be run to find that out.
    if getattr(package, 'CLI_PROTOCOL', None) != _PROTOCOL:
        raise LocalInstallationError(
            f'The installed kfp-local {getattr(package, "__version__", "")} '
            'does not work with this version of kfp. The two are released '
            'together and must be of the same version.\n\n' + HOW_TO_INSTALL
        )
    return package


def endpoints() -> Tuple[str, Optional[str]]:
    """Returns where the local installation that is running is reached.

    It is what its launcher recorded when it started: "kfp local ui" and
    "kfp local server" take the ports they are given, or free ones, and
    list themselves for this user. Nothing is asked of the network.

    Returns:
      The address of the API server, and that of the UI, which is None for
      an installation that was started without one.

    Raises:
      LocalInstallationError: If kfp-local is not installed, if no
        installation is running or the one that is has not finished
        starting, or if several are running: the choice is the caller's.
    """
    load()
    running = importlib.import_module('kfp_local.instance').running_instances()
    if not running:
        raise LocalInstallationError(
            f'No local installation is running. {_HOW_TO_START}'
        )
    if len(running) > 1:
        listed = '\n'.join(
            f'  host={installation.api_endpoint!r}'
            f'  (its data is in {installation.data_dir})'
            for installation in running
        )
        raise LocalInstallationError(
            f'{len(running)} local installations are running, and '
            f'host={HOST!r} does not say which one. Name its address '
            f'instead:\n{listed}'
        )
    if not running[0].ready:
        raise LocalInstallationError(
            f'The local installation over {running[0].data_dir} is still '
            'starting. Try again in a moment.'
        )
    return running[0].api_endpoint, running[0].ui_endpoint
