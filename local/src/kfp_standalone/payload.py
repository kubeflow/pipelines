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
"""Locates the native programs and UI assets shipped with the package."""

import dataclasses
import json
import os
import pathlib
import platform
import shutil
import subprocess
from typing import Optional

from kfp_standalone import instance

# Set to a directory produced by ``local/build.py --payload-only`` to run
# from a source checkout without building a wheel.
PAYLOAD_ENV = 'KFP_LOCAL_PAYLOAD_DIR'

_PACKAGED = pathlib.Path(__file__).parent / '_payload'


@dataclasses.dataclass(frozen=True)
class Payload:
    """The files a local installation runs."""

    root: pathlib.Path
    manifest: dict

    @property
    def api_server(self) -> pathlib.Path:
        return self.root / 'bin' / 'apiserver'

    @property
    def api_config(self) -> pathlib.Path:
        """Directory holding the API server's config.json."""
        return self.root / 'config'

    @property
    def ui_server(self) -> pathlib.Path:
        """Entry script of the UI's Node.js server."""
        return self.root / 'ui' / 'server' / 'dist' / 'server.js'

    @property
    def ui_static(self) -> pathlib.Path:
        """Directory holding the browser application."""
        return self.root / 'ui' / 'client'


def current_platform() -> str:
    return f'{platform.system().lower()}-{platform.machine().lower()}'


def _read_manifest(path: pathlib.Path) -> dict:
    """Returns the payload's manifest, or says that the payload is broken."""
    again = (
        'Build the payload again with local/build.py, or reinstall '
        'kfp-standalone.'
    )
    try:
        manifest = json.loads(path.read_text())
    except (OSError, ValueError) as error:
        raise instance.InstanceError(
            f'The payload manifest {path} cannot be read: {error}. {again}'
        ) from error
    if not isinstance(manifest, dict):
        raise instance.InstanceError(
            f'The payload manifest {path} is not a JSON object. {again}'
        )
    return manifest


def locate() -> Payload:
    """Returns the payload, or explains why this installation has none."""
    override = os.environ.get(PAYLOAD_ENV)
    root = pathlib.Path(override) if override else _PACKAGED
    manifest_path = root / 'manifest.json'
    if not manifest_path.is_file():
        if override:
            raise instance.InstanceError(
                f'{PAYLOAD_ENV}={override!r} is not a kfp-standalone payload. '
                'Build one with: python local/build.py --payload-only <dir>'
            )
        raise instance.InstanceError(
            'This kfp-standalone installation contains no server. It was '
            'installed from source rather than from a built wheel. Build a '
            'wheel with: python local/build.py'
        )
    payload = Payload(root=root, manifest=_read_manifest(manifest_path))
    built_for = payload.manifest.get('platform')
    if built_for != current_platform():
        raise instance.InstanceError(
            f'This kfp-standalone installation was built for {built_for}, but '
            f'this machine is {current_platform()}. Install the wheel for '
            'this platform.'
        )
    # A directory of that name would pass as executable.
    if not payload.api_server.is_file() or not os.access(
        payload.api_server, os.X_OK
    ):
        raise instance.InstanceError(
            f'The API server at {payload.api_server} is missing or not '
            'executable; reinstall kfp-standalone.'
        )
    return payload


def find_node(payload: Payload) -> str:
    """Returns the Node.js executable for the UI, checking its version."""
    node = shutil.which('node')
    if node is None:
        raise instance.InstanceError(
            'The UI needs Node.js, which was not found on PATH. Install '
            f'Node.js {payload.manifest.get("node_major", "")} or newer, or '
            'run "kfp local server" for the API without the UI.'
        )
    required = payload.manifest.get('node_major')
    if required is None:
        return node
    version = subprocess.run(
        [node, '--version'], capture_output=True, text=True, check=False
    ).stdout.strip()
    try:
        major = int(version.lstrip('v').split('.')[0])
    except ValueError:
        major = None
    if major is None or major < int(required):
        raise instance.InstanceError(
            f'The UI needs Node.js {required} or newer, but {node} is '
            f'{version or "of an unknown version"}. Upgrade Node.js, or run '
            '"kfp local server" for the API without the UI.'
        )
    return node


def find_docker() -> Optional[str]:
    return shutil.which('docker')
