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
"""Finds the kfp-local package and its running installation.

It is a separate package, installed by the ``local`` extra, to keep the SDK
small. Unrelated to ``kfp.local``, which runs components without a server.
"""

import importlib
import types
from typing import Optional, Tuple

# The host that selects the installation "kfp local" runs.
HOST = 'local'

# Version of the contract with kfp-local: ``kfp_local.cli.main`` and
# ``kfp_local.instance.running_instances``.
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
    """Why no local installation can be used, worded for the user."""


def load() -> types.ModuleType:
    """Returns the kfp-local package.

    Raises LocalInstallationError if it is missing or incompatible.
    """
    try:
        package = importlib.import_module('kfp_local')
    except ImportError:
        raise LocalInstallationError(_NOT_INSTALLED) from None
    except Exception:  # pylint: disable=broad-except
        # A package that cannot be imported is incompatible; see below.
        package = None
    # Check before importing anything else: kfp-local 1.x was an unrelated
    # project.
    if getattr(package, 'CLI_PROTOCOL', None) != _PROTOCOL:
        raise LocalInstallationError(
            f'The installed kfp-local {getattr(package, "__version__", "")} '
            'does not work with this version of kfp. The two are released '
            'together and must be of the same version.\n\n' + HOW_TO_INSTALL
        )
    return package


def endpoints() -> Tuple[str, Optional[str]]:
    """Returns the running installation's API and UI addresses.

    They come from the launcher's record. The UI's is None without a UI.
    Raises LocalInstallationError unless exactly one installation is
    ready.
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
