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
"""Where an installation keeps its data, and how to find a running one."""

import contextlib
import dataclasses
import errno
import fcntl
import hashlib
import json
import os
import pathlib
import shlex
import shutil
import signal
import socket
import sqlite3
import stat
import subprocess
import tempfile
import time
import urllib.parse
from typing import (
    IO,
    Any,
    Collection,
    Dict,
    Iterator,
    List,
    Optional,
)

# Names within the data directory.
DATABASE = 'metadata.sqlite'
ARTIFACTS = 'artifacts'
LOGS = 'logs'
# What tasks and runs use while they run.
RUNTIME = 'runtime'
# Directories of unreleased task attempts.
STAGING = os.path.join(RUNTIME, 'staging')
INSTANCE_FILE = 'instance.json'
# The servers a launcher starts.
API_SERVER = 'apiserver'
UI_SERVER = 'ui'
SERVERS = (API_SERVER, UI_SERVER)
LOCK_FILE = 'lock'
# Marks a directory as an installation's data; see claim. Only the first line
# counts.
MARKER_FILE = 'kfp-local.installation'
_MARKER_LINE = 'kfp-local installation'
MARKER_TEXT = (
    f'{_MARKER_LINE}\n'
    '"kfp local" keeps the data of an installation in this directory: its '
    'database,\nartifacts and logs. This file is how it knows the directory '
    'as one it set up.\nWithout it nothing here is deleted as the data of an '
    'installation.\n'
)
# What an installation keeps in its data directory, database first. delete_data
# deletes only these, as the directory may hold other files.
_KEPT_BY_AN_INSTALLATION = (
    DATABASE,
    DATABASE + '-wal',
    DATABASE + '-shm',
    DATABASE + '-journal',
    ARTIFACTS,
    LOGS,
    RUNTIME,
    INSTANCE_FILE + '.tmp',
)
# Suffix of the server's lock beside its database; see worker_lock_path. It
# holds the process ID and launch ID.
_WORKER_LOCK_SUFFIX = '.worker.lock'
# Suffix of the shared lock held while the database is open; see use_lock_path.
_USE_LOCK_SUFFIX = '.use.lock'
# Tells the API server which launch it belongs to.
LAUNCH_ID_ENV = 'KFP_RUNTIME_LAUNCH_ID'

# How long a server may take to exit when asked. The API server first finishes
# recording a result, for up to 30 seconds: recordTimeout in
# backend/src/v2/runtime/coordinator/task.go. The tests shorten it.
STOP_TIMEOUT_SECONDS = float(
    os.environ.get('KFP_LOCAL_STOP_TIMEOUT_SECONDS', '45')
)
# How long a killed process may take to disappear.
_KILL_GRACE_SECONDS = 5.0

# The table of unreleased task attempts: RuntimeTask in
# backend/src/apiserver/model/runtime.go.
_ATTEMPTS_IN_FLIGHT = 'runtime_tasks'
# SQLite creates these even for reading.
_SQLITE_FILES = ('-wal', '-shm')
# How long a read of the database waits for another program that has it.
_DATABASE_READ_SECONDS = 2.0

# Characters the API server cannot carry in a file:// artifact URI.
_UNSUPPORTED_PATH_CHARACTERS = '%#?'


class InstanceError(Exception):
    """A problem the user can act on; shown without a traceback."""


def default_data_dir() -> pathlib.Path:
    """Returns the default data directory.

    Follows XDG on every platform, because macOS's usual path contains a
    space.
    """
    base = os.environ.get('XDG_DATA_HOME')
    if base and os.path.isabs(base):
        return pathlib.Path(base) / 'kfp-local'
    return pathlib.Path.home() / '.local' / 'share' / 'kfp-local'


def resolve_data_dir(data_dir: Optional[str]) -> pathlib.Path:
    """Returns the absolute data directory, rejecting unusable ones.

    Links are followed, so that a directory has only one name.
    """
    path = (
        pathlib.Path(data_dir).expanduser() if data_dir else default_data_dir()
    )
    path = pathlib.Path(os.path.realpath(path))
    unsupported = sorted(set(str(path)) & set(_UNSUPPORTED_PATH_CHARACTERS))
    if unsupported:
        raise InstanceError(
            f'The data directory {str(path)!r} contains '
            f'{" ".join(unsupported)}, which artifact locations cannot '
            'contain. Choose another one with --data-dir.'
        )
    return path


def is_installation(data_dir: pathlib.Path) -> bool:
    """Reports whether a launcher set up the directory; see claim."""
    marker = data_dir / MARKER_FILE
    try:
        if marker.is_symlink() or not marker.is_file():
            return False
        with open(marker, encoding='utf-8', errors='replace') as file:
            return file.readline().rstrip('\n') == _MARKER_LINE
    except OSError:
        return False


def _held_already(data_dir: pathlib.Path) -> List[str]:
    """Returns names in the directory that an installation would use."""
    return [
        name
        for name in (
            *_KEPT_BY_AN_INSTALLATION,
            INSTANCE_FILE,
            DATABASE + _WORKER_LOCK_SUFFIX,
            DATABASE + _USE_LOCK_SUFFIX,
        )
        if os.path.lexists(data_dir / name)
    ]


def _write_marker(data_dir: pathlib.Path) -> None:
    """Writes the mark atomically, without replacing anything.

    Raises InstanceError if something else has its name.
    """
    marker = data_dir / MARKER_FILE
    descriptor, written = tempfile.mkstemp(
        dir=data_dir, prefix=MARKER_FILE + '.', suffix='.new'
    )
    try:
        with os.fdopen(descriptor, 'w', encoding='utf-8') as file:
            file.write(MARKER_TEXT)
        try:
            os.link(written, marker)
        except FileExistsError:
            pass
        except OSError:
            # No hard links here, so create it directly if nothing has the name.
            try:
                with open(marker, 'x', encoding='utf-8') as file:
                    file.write(MARKER_TEXT)
            except FileExistsError:
                pass
    finally:
        os.unlink(written)
    if not is_installation(data_dir):
        raise InstanceError(
            f'{marker} exists and is not the mark of a "kfp local" '
            'installation. Remove it, or use another --data-dir.'
        )


def claim(data_dir: pathlib.Path, mark: bool = True) -> None:
    """Sets up a directory as an installation's data, or finds it already is.

    Deleting an installation's data deletes fixed names such as logs, so a
    directory that already has any of them is refused unless marked: they could
    be someone else's files. The mark is permanent.

    With mark=False the directory is only checked. Raises InstanceError if it
    is refused.
    """
    if is_installation(data_dir):
        return
    held = _held_already(data_dir) if data_dir.is_dir() else []
    if held:
        marker = data_dir / MARKER_FILE
        raise InstanceError(
            f'{data_dir} was not set up by "kfp local" and already holds '
            f'{", ".join(held)}. An installation writes under those '
            'names, and deletes most of them with its data. Use an empty '
            'directory, or another --data-dir. If this is the data of an installation '
            'from before installations were marked, mark it yourself and '
            'start again:\n'
            f"  printf '%s\\n' '{_MARKER_LINE}' > {shlex.quote(str(marker))}"
        )
    if not mark:
        return
    _write_marker(data_dir)


@contextlib.contextmanager
def exclusive(data_dir: pathlib.Path) -> Iterator[IO[str]]:
    """Locks the data directory for one launcher until its servers stop.

    Otherwise two launchers could start workers on the same database.
    The lock is released when the launcher ends.

    Yields the locked file. A process that inherits it also holds the
    lock; see recording. Raises InstanceError if the lock is taken.
    """
    handle = open(data_dir / LOCK_FILE, 'a+')
    try:
        try:
            fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except OSError:
            running = read_instance(data_dir)
            which = (
                f'process {running.pid}, API at {running.api_endpoint}'
                if running is not None
                else 'it is just starting or stopping'
            )
            raise InstanceError(
                f'A local installation is already running over {data_dir} '
                f'({which}). Stop it first, or use another --data-dir.'
            ) from None
        yield handle
    finally:
        # Closing the file releases the lock.
        handle.close()


# Fixes the time zone and language of ps, because start times are compared
# across processes.
_START_TIME_ENVIRONMENT = {'TZ': 'UTC', 'LC_ALL': 'C'}

# Run by sh with the record file, launch ID and server command. exec keeps the
# process ID. Without a start time, a later launcher cannot verify the process
# and stops nothing.
_RECORD_THEN_RUN = """\
record=$1 launch=$2
shift 2
started=$(TZ=UTC LC_ALL=C ps -o lstart= -p $$ 2>/dev/null)
printf '%s\\n%s\\n%s\\n' $$ "$started" "$launch" > "$record.tmp" &&
    mv -f "$record.tmp" "$record" || {
    echo "kfp local: this process could not record itself in $record," \\
        "so the server was not started." >&2
    exit 70
}
exec "$@" < /dev/null
"""


def recording(
    command: List[str], record: pathlib.Path, launch_id: str
) -> List[str]:
    """Returns a command that records its own process and then becomes the
    server.

    The launcher may die before recording a server it started. This way the
    next start can always find it; see stop_orphans.

    Start it with the file from exclusive as stdin: it holds the lock until it
    has recorded itself. record is from server_record.
    """
    return [
        '/bin/sh',
        '-c',
        _RECORD_THEN_RUN,
        'kfp-local',
        str(record),
        launch_id,
        *command,
    ]


def server_record(
    data_dir: pathlib.Path,
    server: str,
    directory: Optional[pathlib.Path] = None,
) -> pathlib.Path:
    """Returns the file in which a server records itself.

    It is beside the installation's registration, not in the data
    directory, where the name could be someone else's file. directory is
    for another launcher's records; see records_directory.
    """
    name = f'{_registration(data_dir).name}.{server}'
    return (directory or records_directory()) / name


def records_directory() -> pathlib.Path:
    """Returns where this process's servers record themselves.

    Launchers record it, because it depends on their environment.
    """
    return state_dir() / 'instances'


def _record_directories(record: Optional['Instance']) -> List[pathlib.Path]:
    """Returns where a launch's servers may have recorded themselves: the
    recorded directory, and this process's own."""
    directories = [records_directory()]
    # The record may be writable by others, so take only the directory from it.
    if record is not None and os.path.isabs(record.records):
        directories.insert(0, pathlib.Path(record.records))
    return list(dict.fromkeys(directories))


def _self_recorded(
    data_dir: pathlib.Path, record: 'Instance'
) -> List[Dict[str, Any]]:
    """Returns a launch's servers as they recorded themselves; see
    recording."""
    servers: List[Dict[str, Any]] = []
    if not record.launch_id:
        return servers
    for file in (
        server_record(data_dir, server, directory)
        for directory in _record_directories(record)
        for server in SERVERS
    ):
        try:
            pid, started, launch = (
                line.strip() for line in file.read_text().split('\n')[:3]
            )
            if launch == record.launch_id:
                servers.append({'pid': int(pid), 'started': started})
        except (OSError, ValueError):
            # Not a record, or one that was not written to its end.
            continue
    return servers


def process_start_time(pid: int) -> str:
    """Returns a process's start time as printed by ps in UTC, or ''.

    Together with the process ID it identifies a process.
    """
    try:
        return subprocess.run(
            ['ps', '-o', 'lstart=', '-p', str(pid)],
            env={**os.environ, **_START_TIME_ENVIRONMENT},
            capture_output=True,
            text=True,
            check=False,
        ).stdout.strip()
    except OSError:
        return ''


def _is_process(pid: int, started: str) -> bool:
    """Reports whether the process that was recorded still exists."""
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    except PermissionError:
        # Exists, but belongs to another user.
        return True
    # Older records have no start time.
    return not started or process_start_time(pid) == started


@dataclasses.dataclass(frozen=True)
class Instance:
    """A local installation, as its launcher recorded it."""

    pid: int
    api_endpoint: str
    ui_endpoint: Optional[str]
    data_dir: str
    # When the launcher started; see process_start_time.
    started: str = ''
    # Started servers, as {'pid': ..., 'started': ...}. They can outlive the
    # launcher.
    servers: List[Dict[str, Any]] = dataclasses.field(default_factory=list)
    # False while the servers are still starting.
    ready: bool = True
    # Identifies this launch. The API server writes it into its lock, so a
    # server can be recognized even if the launcher died before recording it.
    launch_id: str = ''
    # Where this launch's servers record themselves; see server_record. It
    # depends on the launcher's environment, so the next launcher needs it.
    records: str = ''
    # Every port of the installation, also before its servers listen on them.
    ports: List[int] = dataclasses.field(default_factory=list)

    def to_json(self) -> str:
        return json.dumps(dataclasses.asdict(self), indent=2)


def state_dir() -> pathlib.Path:
    """Returns where this user's running installations are listed."""
    base = os.environ.get('XDG_STATE_HOME')
    if base and os.path.isabs(base):
        return pathlib.Path(base) / 'kfp-local'
    return pathlib.Path.home() / '.local' / 'state' / 'kfp-local'


def _registration(data_dir: pathlib.Path) -> pathlib.Path:
    name = hashlib.sha256(str(data_dir).encode()).hexdigest()[:16]
    return state_dir() / 'instances' / name


@contextlib.contextmanager
def _registrations() -> Iterator[None]:
    """Locks the list of running installations while it is changed.

    This stops a stale registration's removal from deleting one that a
    new launcher just wrote under the same name.
    """
    directory = state_dir()
    directory.mkdir(parents=True, exist_ok=True)
    with open(directory / 'instances.lock', 'a+') as handle:
        fcntl.flock(handle, fcntl.LOCK_EX)
        # Closing the file releases the lock.
        yield


@contextlib.contextmanager
def picking_ports() -> Iterator[List[int]]:
    """Yields the ports of running installations, with the choice locked.

    A launcher records its ports before it leaves this block, so two
    that start together do not pick the same ones.
    """
    directory = state_dir()
    directory.mkdir(parents=True, exist_ok=True)
    with open(directory / 'ports.lock', 'a+') as handle:
        fcntl.flock(handle, fcntl.LOCK_EX)
        yield [port for other in running_instances() for port in other.ports]


def write_instance(data_dir: pathlib.Path, instance: Instance) -> None:
    """Records the installation for other commands to find."""
    target = data_dir / INSTANCE_FILE
    temporary = data_dir / (INSTANCE_FILE + '.tmp')
    temporary.write_text(instance.to_json())
    os.replace(temporary, target)
    # Lets "kfp local env" find the installation.
    registration = _registration(data_dir)
    registration.parent.mkdir(parents=True, exist_ok=True)
    with _registrations():
        registration.write_text(str(data_dir))


def remove_instance(data_dir: pathlib.Path) -> List[pathlib.Path]:
    """Removes the records of the launcher and its servers.

    Returns server records that could not be removed from another
    launcher's directory. Nothing reads them any more. Other failures
    are errors.
    """
    # Read before it goes: it says where the servers recorded themselves.
    launched = read_record(data_dir)
    for record in (data_dir / INSTANCE_FILE, _registration(data_dir)):
        try:
            record.unlink()
        except FileNotFoundError:
            pass
    # Remove the servers' own records along with the launcher's.
    left = []
    for directory in _record_directories(launched):
        for server in SERVERS:
            record = server_record(data_dir, server, directory)
            for file in (record, record.with_name(record.name + '.tmp')):
                try:
                    file.unlink(missing_ok=True)
                except OSError:
                    if directory == records_directory():
                        raise
                    left.append(file)
    return left


def read_record(data_dir: pathlib.Path) -> Optional[Instance]:
    """Returns what a launcher recorded, whether or not it still runs."""
    try:
        content = json.loads((data_dir / INSTANCE_FILE).read_text())
        return Instance(**content)
    except (FileNotFoundError, ValueError, TypeError):
        return None


def read_instance(data_dir: pathlib.Path) -> Optional[Instance]:
    """Returns the running installation over the data directory, if any."""
    record = read_record(data_dir)
    if record is None or not _is_process(record.pid, record.started):
        return None
    return record


def _unregister_unless_running(
    registration: pathlib.Path,
) -> Optional[Instance]:
    """Removes a stale registration, checking again with the list locked.

    Returns the installation if it is running after all.
    """
    with _registrations():
        try:
            running = read_instance(pathlib.Path(registration.read_text()))
        except OSError:
            return None
        if running is None:
            try:
                registration.unlink()
            except OSError:
                pass
        return running


def running_instances() -> List[Instance]:
    """Returns this user's running installations.

    ``kfp.client.local_installation`` also calls this, and reads
    ``api_endpoint``, ``ui_endpoint``, ``data_dir`` and ``ready``.
    """
    found = []
    listed = set()
    try:
        registrations = sorted((state_dir() / 'instances').iterdir())
    except FileNotFoundError:
        return found
    for registration in registrations:
        # Skip servers' own records, named after a registration plus the server;
        # see server_record.
        if '.' in registration.name:
            continue
        try:
            registered = registration.read_text()
        except OSError:
            continue
        # A registration may be empty while it is being written. Do not read
        # that as the current directory.
        running = (
            read_instance(pathlib.Path(registered)) if registered else None
        )
        if running is None:
            # Stale, or read while being written: check again with the lock.
            running = _unregister_unless_running(registration)
        if running is None:
            continue
        # Links can register an installation twice. Compare resolved
        # directories, not the text read above, which may have been empty.
        directory = os.path.realpath(running.data_dir)
        if directory not in listed:
            listed.add(directory)
            found.append(running)
    return found


def find_instance(
    data_dir: Optional[str],
    start: str = 'Start one with "kfp local ui" or "kfp local server".',
) -> Instance:
    """Returns the installation over data_dir, or else the only one running.

    start tells the user what to run if there is none. Raises
    InstanceError if there is none, it is still starting, or the choice
    is ambiguous.
    """
    if data_dir:
        resolved = resolve_data_dir(data_dir)
        candidates = [read_instance(resolved)]
        if candidates[0] is None:
            raise InstanceError(
                f'No local installation is running over {resolved}. {start}'
            )
    else:
        candidates = running_instances()
        if not candidates:
            raise InstanceError(f'No local installation is running. {start}')
        if len(candidates) > 1:
            listed = '\n'.join(
                f'  --data-dir {shlex.quote(candidate.data_dir)}'
                f'  ({candidate.api_endpoint})'
                for candidate in candidates
            )
            raise InstanceError(
                f'{len(candidates)} local installations are running. Say '
                f'which one:\n{listed}'
            )
    if not candidates[0].ready:
        raise InstanceError(
            f'The local installation over {candidates[0].data_dir} is still '
            'starting. Try again in a moment.'
        )
    return candidates[0]


def stop_orphans(
    data_dir: pathlib.Path, timeout: float = STOP_TIMEOUT_SECONDS
) -> List[int]:
    """Stops servers left by a launcher that was killed.

    They would keep the ports and the database. Only a process with the
    recorded start time is signaled, through a pidfd where available;
    otherwise the start time is checked again before each signal.

    The caller must remove the record only after stop_unrecorded_server,
    which needs its launch ID.

    Returns the stopped process IDs. Raises InstanceError if a server
    does not stop, or a process cannot be identified.
    """
    record = read_record(data_dir)
    if record is None or _is_process(record.pid, record.started):
        return []
    # Servers recorded by the launcher and by themselves. Prefer entries with a
    # start time.
    servers: Dict[int, Dict[str, Any]] = {}
    for server in (
        *_self_recorded(data_dir, record),
        *record.servers,
    ):
        if server.get('started') or server['pid'] not in servers:
            servers[server['pid']] = server
    recorded: List[_Orphan] = []
    try:
        # Open each handle before checking the process, so that both refer to
        # the same one.
        for server in servers.values():
            try:
                handle = _handle_on(server['pid'])
            except ProcessLookupError:
                # Gone. A process that gets the ID after this is another.
                continue
            except OSError as error:
                raise InstanceError(
                    f'No handle could be had on process {server["pid"]}, '
                    f'which an earlier "kfp local" over {data_dir} left as '
                    f'a server: {error.strerror}. Nothing was sent to it, '
                    'since without the handle it could be another process '
                    'by the time. Start again; if this goes on, stop the '
                    'process yourself.'
                ) from error
            recorded.append(
                _Orphan(server['pid'], server.get('started', ''), handle)
            )
        # Includes processes that cannot be verified: they are not signaled, but
        # not taken for gone either.
        orphans = [orphan for orphan in recorded if orphan.is_still_there()]
        remaining = orphans
        for signum, grace in (
            (signal.SIGTERM, timeout),
            (signal.SIGKILL, _KILL_GRACE_SECONDS),
        ):
            asked = [orphan for orphan in remaining if orphan.send(signum)]
            deadline = time.monotonic() + grace
            while True:
                remaining = [
                    orphan for orphan in remaining if orphan.is_still_there()
                ]
                # Only what was asked to stop is waited for.
                if time.monotonic() > deadline or not any(
                    orphan in remaining for orphan in asked
                ):
                    break
                time.sleep(0.1)
        problems = []
        stuck = [orphan.pid for orphan in remaining if orphan.known]
        if stuck:
            problems.append(
                f'Servers left by an earlier "kfp local" over {data_dir} '
                f'(processes {", ".join(map(str, stuck))}) did not stop. '
                'Stop them, then start again.'
            )
        unknown = [orphan.pid for orphan in remaining if not orphan.known]
        if unknown:
            problems.append(
                f'An earlier "kfp local" over {data_dir} left servers with '
                f'the IDs of processes {", ".join(map(str, unknown))}. Their '
                'start times, which say whether these are the servers, are '
                'not recorded or cannot be read, so they were not stopped. '
                'Stop them if they are the servers, then start again. If '
                f'they are not, remove {data_dir / INSTANCE_FILE}.'
            )
        if problems:
            raise InstanceError(' '.join(problems))
        return [orphan.pid for orphan in orphans]
    finally:
        for orphan in recorded:
            orphan.close()


def worker_lock_path(data_dir: pathlib.Path) -> pathlib.Path:
    """Returns the lock the API server holds while it executes runs.

    It is beside the resolved database. The rules must match
    ResolveWorkerLockPath in backend/src/apiserver/kfpruntime/lock.go.
    """
    return _beside_the_database(data_dir, _WORKER_LOCK_SUFFIX)


def use_lock_path(data_dir: pathlib.Path) -> pathlib.Path:
    """Returns the lock that every process with the database open shares.

    Holding it exclusively, as delete_data does, keeps the database
    closed. It also covers API servers with an external worker, which
    hold no worker lock. The rules must match ResolveDatabaseUsePath in
    backend/src/apiserver/kfpruntime/lock.go.
    """
    return _beside_the_database(data_dir, _USE_LOCK_SUFFIX)


def _beside_the_database(data_dir: pathlib.Path, suffix: str) -> pathlib.Path:
    """Returns the resolved database path with the suffix added."""
    return pathlib.Path(_resolve_name(str(data_dir / DATABASE)) + suffix)


# Limit on links followed in one name, above any operating system's.
_MAX_LINK_HOPS = 255


def _resolve_name(name: str) -> str:
    """Follows the links in a path, including links to missing files.

    Must match resolveName in backend/src/apiserver/kfpruntime/lock.go,
    so that the server and launcher find the same lock.

    ".." is resolved after following links, as the operating system
    does, and missing parts are kept. Raises InstanceError for a link
    loop or a part that cannot be read.
    """
    # Not normalized: ".." must be resolved after links are followed.
    absolute = name
    if not os.path.isabs(absolute):
        try:
            absolute = os.getcwd() + os.sep + name
        except OSError as error:
            raise InstanceError(
                f'{name} is relative, and the working directory cannot be '
                f'read: {error.strerror}.'
            ) from error
    pending = _parts(absolute)
    resolved = os.sep
    hops = 0
    while pending:
        part = pending.pop(0)
        if part == '..':
            resolved = os.path.dirname(resolved)
            continue
        following = os.path.join(resolved, part)
        try:
            is_link = stat.S_ISLNK(os.lstat(following).st_mode)
        except (FileNotFoundError, NotADirectoryError):
            # Nothing yet.
            is_link = False
        except OSError as error:
            # This may be a link, so do not treat it as missing.
            raise InstanceError(
                f'{following}, a part of {name}, cannot be looked at: '
                f'{error.strerror}. Where that name leads cannot be told, '
                'so it is not known which database it is.'
            ) from error
        if not is_link:
            # A file or directory, or nothing yet.
            resolved = following
            continue
        try:
            target = os.readlink(following)
        except OSError as error:
            raise InstanceError(
                f'The link {following}, a part of {name}, cannot be '
                f'followed: {error.strerror}. Where that name leads cannot '
                'be told, so it is not known which database it is.'
            ) from error
        hops += 1
        if hops > _MAX_LINK_HOPS:
            raise InstanceError(
                f'The symbolic links in {name} do not come to an end: it '
                f'leads through more than {_MAX_LINK_HOPS} of them, which '
                'is taken for links that lead back to themselves. Where '
                'that name leads cannot be told, so it is not known which '
                'database it is.'
            )
        if os.path.isabs(target):
            resolved = os.sep
        pending = _parts(target) + pending
    return resolved


def _parts(path: str) -> List[str]:
    """Splits a path, dropping empty and "." parts."""
    return [part for part in path.split('/') if part not in ('', '.')]


def _worker_lock_is_free(data_dir: pathlib.Path) -> bool:
    """Reports whether no server holds the installation's worker lock."""
    try:
        handle = open(worker_lock_path(data_dir), 'r+')
    except FileNotFoundError:
        return True
    with handle:
        try:
            fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except OSError:
            return False
        # Closing the file gives the lock back.
        return True


def stop_unrecorded_server(
    data_dir: pathlib.Path,
    launch_id: str,
    timeout: float = STOP_TIMEOUT_SECONDS,
) -> Optional[int]:
    """Stops an API server that a dead launcher started but did not record.

    The server's lock holds its process ID and launch ID. It is only
    stopped if launch_id, from the dead launcher's record, matches.

    Returns the stopped process ID, or None. Raises InstanceError if
    another server holds the lock, or the server does not stop.
    """
    lock = worker_lock_path(data_dir)
    if _worker_lock_is_free(data_dir):
        return None
    try:
        holder = lock.read_text().split('\n')
        pid = int(holder[0].strip())
        held_for = holder[1].strip() if len(holder) > 1 else ''
    except (OSError, ValueError):
        pid, held_for = 0, ''
    if not pid or not launch_id or held_for != launch_id:
        who = f'process {pid}' if pid else 'a process'
        raise InstanceError(
            f'Pipelines are already being executed over {data_dir} by {who}, '
            f'which holds {lock}. Nothing says that "kfp local" started it, '
            'so it is not stopped. Stop it yourself'
            + (f' (kill {pid})' if pid else '')
            + ', or use another --data-dir.'
        )
    deadline = time.monotonic() + timeout
    for signum in (signal.SIGTERM, signal.SIGKILL):
        try:
            os.kill(pid, signum)
        except ProcessLookupError:
            pass
        while time.monotonic() < deadline:
            if _worker_lock_is_free(data_dir):
                return pid
            time.sleep(0.1)
        deadline = time.monotonic() + _KILL_GRACE_SECONDS
    raise InstanceError(
        f'The server left by an earlier "kfp local" over {data_dir} '
        f'(process {pid}) did not stop. Stop it, then start again.'
    )


def _lock_names(data_dir: pathlib.Path, suffix: str) -> List[pathlib.Path]:
    """Returns the names a server may use for a lock while data is deleted.

    If the database is a link, the lock is beside its target, but beside
    the link's own name once the link is deleted.
    """
    beside_the_name = data_dir / (DATABASE + suffix)
    return list(
        dict.fromkeys((_beside_the_database(data_dir, suffix), beside_the_name))
    )


@contextlib.contextmanager
def _as_worker(data_dir: pathlib.Path, lock: pathlib.Path) -> Iterator[None]:
    """Holds a worker lock, so that no server can start executing runs.

    Raises InstanceError if a server holds it.
    """
    # The database's directory may not exist yet; the server creates it too.
    lock.parent.mkdir(parents=True, exist_ok=True)
    with open(lock, 'a+') as handle:
        try:
            fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except OSError:
            handle.seek(0)
            holder = handle.read().split('\n')[0].strip()
            raise InstanceError(
                f'Pipelines are being executed over {data_dir} by '
                + (f'process {holder}' if holder.isdigit() else 'a process')
                + f', which holds {lock}. Stop it first.'
            ) from None
        # Record the holder, for a server that finds the lock taken.
        handle.truncate(0)
        handle.write(f'{os.getpid()}\n\n')
        handle.flush()
        # Closing the file gives the lock back.
        yield


@contextlib.contextmanager
def _with_the_database_closed(
    data_dir: pathlib.Path, lock: pathlib.Path
) -> Iterator[None]:
    """Holds a use lock exclusively, so that no process can open the database.

    Raises InstanceError if one has it open.
    """
    lock.parent.mkdir(parents=True, exist_ok=True)
    with open(lock, 'a+') as handle:
        try:
            fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except OSError:
            raise InstanceError(
                f'A server has the database of the installation over '
                f'{data_dir} open: it holds {lock}. That can be an API '
                'server that somebody started without "kfp local", also '
                'one that executes no runs. Stop it first.'
            ) from None
        # Closing the file gives the lock back.
        yield


def _is_not_there(path: pathlib.Path) -> bool:
    """Reports whether nothing has the name: no file, and no link either,
    wherever it leads. What cannot be looked at counts as being there."""
    try:
        os.lstat(path)
    except FileNotFoundError:
        return True
    except OSError:
        return False
    return False


def _attempts_in_flight(data_dir: pathlib.Path) -> int:
    """Returns the number of unreleased task attempts in the database.

    The database is opened read-only, and any files SQLite creates
    beside it are removed. The caller must hold the locks as delete_data
    does.

    Raises InstanceError if the database cannot be read, since tasks may
    then be running.
    """
    database = data_dir / DATABASE
    # SQLite puts its files beside the resolved path.
    real = _resolve_name(str(database))
    try:
        os.stat(real)
    except FileNotFoundError:
        # Only a missing file means no database; other errors do not.
        return 0
    except OSError as error:
        raise InstanceError(
            f'The database of the installation over {data_dir}, {real}, '
            'could not be looked at to see whether it has tasks in flight: '
            f'{error.strerror}. Nothing is deleted.'
        ) from error
    made = [
        beside
        for beside in (pathlib.Path(real + suffix) for suffix in _SQLITE_FILES)
        if _is_not_there(beside)
    ]
    try:
        connection = sqlite3.connect(
            f'file:{urllib.parse.quote(real)}?mode=ro',
            uri=True,
            timeout=_DATABASE_READ_SECONDS,
        )
        try:
            if not connection.execute(
                "SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?",
                (_ATTEMPTS_IN_FLIGHT,),
            ).fetchone():
                return 0
            return connection.execute(
                f'SELECT COUNT(*) FROM "{_ATTEMPTS_IN_FLIGHT}"'
            ).fetchone()[0]
        finally:
            connection.close()
    except sqlite3.Error as error:
        raise InstanceError(
            f'The database of the installation over {data_dir}, {database}, '
            'could not be read to see whether it has tasks in flight: '
            f'{error}. Nothing is deleted. If another program has it open, '
            'close that; if it is damaged, delete the data yourself.'
        ) from error
    finally:
        for beside in made:
            beside.unlink(missing_ok=True)


def delete_data(data_dir: pathlib.Path) -> None:
    """Deletes a stopped installation's database, artifacts and logs.

    It holds the launcher, worker and use locks throughout, under every name a
    server may use (see _lock_names), so that nothing can start meanwhile. The
    lock files stay: a deleted lock no longer excludes anyone.

    It refuses while task attempts are unreleased, because only the database
    says which containers and processes are theirs.

    Only directories a launcher marked are accepted (see claim), and only an
    installation's own files are deleted. A linked database's target is kept.

    Raises InstanceError if any of this prevents the deletion.
    """
    if not data_dir.is_dir():
        return
    # Looked for before the directory is taken, which makes a file in it.
    if not is_installation(data_dir):
        raise InstanceError(
            f'{data_dir} is not the data directory of a "kfp local": none '
            'has set it up as one, which would have left its mark there, '
            f'the file {MARKER_FILE}. Nothing is deleted.'
        )
    with exclusive(data_dir):
        if (data_dir / INSTANCE_FILE).exists():
            # The launcher is gone, and its record is needed to find what it
            # left.
            raise InstanceError(
                f'A "kfp local" over {data_dir} ended without stopping its '
                'servers, which may still be running. Start it again, which '
                'stops them, and stop it. Then delete the data.'
            )
        # Resolve the names before the database goes. All deleters take them in
        # this order.
        worker_locks = _lock_names(data_dir, _WORKER_LOCK_SUFFIX)
        use_locks = _lock_names(data_dir, _USE_LOCK_SUFFIX)
        for lock in (*worker_locks, *use_locks):
            for name in _KEPT_BY_AN_INSTALLATION:
                if data_dir / name not in lock.parents:
                    continue
                # A lock file deleted with the directory would be recreated, and
                # no longer exclude anyone.
                raise InstanceError(
                    f'The database of the installation over {data_dir} is '
                    f'a link into {data_dir / name}, which is deleted with '
                    f'the data. With it would go {lock}, the lock that '
                    'keeps a server from starting meanwhile. Move the '
                    'database out of that directory, or delete the data '
                    'yourself.'
                )
        with contextlib.ExitStack() as held:
            for lock in worker_locks:
                held.enter_context(_as_worker(data_dir, lock))
            for lock in use_locks:
                held.enter_context(_with_the_database_closed(data_dir, lock))
            try:
                attempts = sorted(os.listdir(data_dir / STAGING))
            except (FileNotFoundError, NotADirectoryError):
                attempts = []
            if attempts:
                raise InstanceError(
                    f'Tasks of the installation over {data_dir} have not '
                    'been released, and may still be running:\n'
                    + ''.join(f'  {attempt}\n' for attempt in attempts)
                    + 'Start it again, wait for its runs to end or terminate '
                    'them, run "kfp local gc" and stop it. Then delete the '
                    'data.'
                )
            # Servers started by others may stage elsewhere, but the database
            # lists their attempts too.
            in_flight = _attempts_in_flight(data_dir)
            if in_flight:
                raise InstanceError(
                    f'The database of the installation over {data_dir} has '
                    f'{in_flight} task attempt{"s" if in_flight > 1 else ""} '
                    'in flight, which may still be running and which only '
                    'the database says how to take up again. They have to '
                    'be released first, by a server that finds their '
                    'files. For what "kfp local" started: start the '
                    'installation again, wait for its runs to end or '
                    'terminate them, run "kfp local gc" and stop it. For '
                    'what a server or worker started that somebody ran by '
                    'hand with a staging root of its own '
                    '(Runtime.StagingRoot): start that one again the same '
                    'way, with the same staging root, which is where the '
                    'files of its attempts are, and let it release them. '
                    'Then delete the data.'
                )
            # Delete the database first, while its name still leads to the locks
            # held. The lock files are not deleted.
            for name in _KEPT_BY_AN_INSTALLATION:
                entry = data_dir / name
                if entry.is_dir() and not entry.is_symlink():
                    shutil.rmtree(entry)
                else:
                    entry.unlink(missing_ok=True)


def _exists(pid: int) -> bool:
    """Reports whether a process is running.

    Zombies count as gone: they hold no ports or locks.
    """
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    except PermissionError:
        return True
    try:
        state = subprocess.run(
            ['ps', '-o', 'stat=', '-p', str(pid)],
            capture_output=True,
            text=True,
            check=False,
        ).stdout.strip()
    except OSError:
        return True
    return not state.startswith('Z')


def _is_recorded_process(pid: int, started: str) -> Optional[bool]:
    """Reports whether the recorded process still exists, or None if
    unknown."""
    if not _exists(pid):
        return False
    if not started:
        return None
    now = process_start_time(pid)
    if not now:
        return None
    return now == started


# A pidfd (Linux only) reaches this process or none, even if the ID is reused.
_pidfd_open = getattr(os, 'pidfd_open', None)
_pidfd_send_signal = getattr(signal, 'pidfd_send_signal', None)


# Old kernels and container seccomp filters refuse pidfds.
_NO_HANDLES = (errno.ENOSYS, errno.EPERM)


def _handle_on(pid: int) -> Optional[int]:
    """Returns a pidfd for the process, or None if unsupported.

    Raises ProcessLookupError if there is no such process, and OSError for
    other failures: falling back to the ID would then risk signaling another
    process.
    """
    if _pidfd_open is None or _pidfd_send_signal is None:
        return None
    try:
        return _pidfd_open(pid)
    except OSError as error:
        if error.errno in _NO_HANDLES:
            return None
        raise


@dataclasses.dataclass(eq=False)
class _Orphan:
    """A server recorded by a dead launcher or by itself."""

    pid: int
    # When it started, as recorded: with the ID, what it is told by.
    started: str
    # A handle from when stop_orphans began, if supported.
    handle: Optional[int]
    # Whether the process was verified to be the recorded one.
    known: bool = False

    def is_still_there(self) -> bool:
        """Reports whether the server may still exist."""
        still = _is_recorded_process(self.pid, self.started)
        self.known = self.known or bool(still)
        return still is not False

    def send(self, signum: int) -> bool:
        """Signals the server and no other process, and returns whether it did.

        Without a handle, the process is checked just before the signal.
        """
        try:
            if self.handle is None:
                if not _is_recorded_process(self.pid, self.started):
                    return False
                os.kill(self.pid, signum)
            else:
                if not self.known:
                    # Not seen to be the server so far; looked at again.
                    self.is_still_there()
                if not self.known:
                    return False
                _pidfd_send_signal(self.handle, signum)
        except ProcessLookupError:
            return False
        return True

    def close(self) -> None:
        if self.handle is not None:
            os.close(self.handle)
            self.handle = None


def _bind(port: int) -> Optional[int]:
    """Returns the bound loopback port, or None if it is taken.

    Uses SO_REUSEADDR like the servers. Otherwise lingering connections
    would block a restart on the same port.
    """
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as probe:
        probe.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        try:
            probe.bind(('127.0.0.1', port))
        except OSError:
            return None
        return probe.getsockname()[1]


def free_port(preferred: int, taken: Collection[int] = ()) -> int:
    """Returns the preferred loopback port, or a free one if it is in use or in
    taken."""
    if preferred not in taken:
        port = _bind(preferred)
        if port is not None:
            return port
    # The system may pick a port it just gave out.
    for _ in range(16):
        port = _bind(0)
        if port is not None and port not in taken:
            return port
    raise InstanceError('No free port is available on 127.0.0.1.')


def port_is_free(port: int) -> bool:
    return _bind(port) is not None
