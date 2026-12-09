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
"""Where a local installation keeps its data, and how a running one is
found."""

import dataclasses
import json
import os
import pathlib
import socket
from typing import Optional

# Names within the data directory.
DATABASE = 'metadata.sqlite'
ARTIFACTS = 'artifacts'
LOGS = 'logs'
INSTANCE_FILE = 'instance.json'

# Characters the API server cannot carry in a file:// artifact URI.
_UNSUPPORTED_PATH_CHARACTERS = '%#?'


class InstanceError(Exception):
    """A problem the user can act on; shown without a traceback."""


def default_data_dir() -> pathlib.Path:
    """Returns the data directory used when none is given.

    Follows the XDG base directory convention on every platform, so
    the path never contains a space, which ``~/Library/Application
    Support`` would.
    """
    base = os.environ.get('XDG_DATA_HOME')
    if base and os.path.isabs(base):
        return pathlib.Path(base) / 'kfp-local'
    return pathlib.Path.home() / '.local' / 'share' / 'kfp-local'


def resolve_data_dir(data_dir: Optional[str]) -> pathlib.Path:
    """Returns the absolute data directory, rejecting unusable ones."""
    path = (
        pathlib.Path(data_dir).expanduser() if data_dir else default_data_dir()
    )
    path = pathlib.Path(os.path.abspath(path))
    unsupported = sorted(set(str(path)) & set(_UNSUPPORTED_PATH_CHARACTERS))
    if unsupported:
        raise InstanceError(
            f'The data directory {str(path)!r} contains '
            f'{" ".join(unsupported)}, which artifact locations cannot '
            'contain. Choose another one with --data-dir.'
        )
    return path


@dataclasses.dataclass(frozen=True)
class Instance:
    """A running local installation."""

    pid: int
    api_endpoint: str
    ui_endpoint: Optional[str]
    data_dir: str

    def to_json(self) -> str:
        return json.dumps(dataclasses.asdict(self), indent=2)


def _is_running(pid: int) -> bool:
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    except PermissionError:
        # Exists, but belongs to another user.
        return True
    return True


def write_instance(data_dir: pathlib.Path, instance: Instance) -> None:
    """Records the running instance for ``kfp local env`` to find."""
    target = data_dir / INSTANCE_FILE
    temporary = data_dir / (INSTANCE_FILE + '.tmp')
    temporary.write_text(instance.to_json())
    os.replace(temporary, target)


def remove_instance(data_dir: pathlib.Path) -> None:
    try:
        (data_dir / INSTANCE_FILE).unlink()
    except FileNotFoundError:
        pass


def read_instance(data_dir: pathlib.Path) -> Optional[Instance]:
    """Returns the instance running over the data directory, if any.

    A file left behind by a process that no longer exists is ignored.
    """
    try:
        content = json.loads((data_dir / INSTANCE_FILE).read_text())
        instance = Instance(**content)
    except (FileNotFoundError, ValueError, TypeError):
        return None
    return instance if _is_running(instance.pid) else None


def _bind(port: int) -> Optional[int]:
    """Returns the loopback port bound, or None if the port is taken.

    The servers listen with SO_REUSEADDR, so the probe must too: without
    it a port that was listening a moment ago is refused while its
    closed connections linger, and an installation could not be
    restarted on the same ports right after it stopped. A port that
    still has a listener is refused either way.
    """
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as probe:
        probe.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        try:
            probe.bind(('127.0.0.1', port))
        except OSError:
            return None
        return probe.getsockname()[1]


def free_port(preferred: int) -> int:
    """Returns the preferred loopback port, or a free one if it is taken."""
    for candidate in (preferred, 0):
        port = _bind(candidate)
        if port is not None:
            return port
    raise InstanceError('No free port is available on 127.0.0.1.')


def port_is_free(port: int) -> bool:
    return _bind(port) is not None
