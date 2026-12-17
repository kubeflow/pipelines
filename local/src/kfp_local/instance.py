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
# Holds a directory for each task attempt, from its start until it is
# released. The API server makes it, here because the launcher tells it to.
STAGING = os.path.join(RUNTIME, 'staging')
INSTANCE_FILE = 'instance.json'
# The servers a launcher starts.
API_SERVER = 'apiserver'
UI_SERVER = 'ui'
SERVERS = (API_SERVER, UI_SERVER)
LOCK_FILE = 'lock'
# What a launcher leaves in a directory it sets up as the data of an
# installation, and what tells such a directory from any other: see claim.
# Its first line is what counts; the rest is for whoever finds the file.
MARKER_FILE = 'kfp-local.installation'
_MARKER_LINE = 'kfp-local installation'
MARKER_TEXT = (
    f'{_MARKER_LINE}\n'
    '"kfp local" keeps the data of an installation in this directory: its '
    'database,\nartifacts and logs. This file is how it knows the directory '
    'as one it set up.\nWithout it nothing here is deleted as the data of an '
    'installation.\n'
)
# What an installation keeps in its data directory, besides the launcher's
# record and the locks: the database first, then the files SQLite keeps
# beside it, and the directories. delete_data deletes these and nothing
# else, since a data directory can be one that holds other things as well.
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
# What the API server adds to the name of its database for the lock it holds
# for as long as it runs; see worker_lock_path. The lock holds the server's
# process ID and, on the next line, the launch ID it was started with.
_WORKER_LOCK_SUFFIX = '.worker.lock'
# And for the lock that every process holds, shared, while it has the
# database open; see use_lock_path.
_USE_LOCK_SUFFIX = '.use.lock'
# Tells the API server which launch it belongs to.
LAUNCH_ID_ENV = 'KFP_RUNTIME_LAUNCH_ID'

# How long a process may take to be gone after it was killed. A kill cannot
# be refused, but the process is not gone the moment it is sent.
_KILL_GRACE_SECONDS = 5.0

# The table in which the API server has a row for each task attempt that is
# in flight: launched, and not released yet. RuntimeTask in
# backend/src/apiserver/model/runtime.go.
_ATTEMPTS_IN_FLIGHT = 'runtime_tasks'
# What SQLite keeps beside a database while it is open, and makes also to
# read one.
_SQLITE_FILES = ('-wal', '-shm')
# How long a read of the database waits for another program that has it.
_DATABASE_READ_SECONDS = 2.0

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
    """Returns the absolute data directory, rejecting unusable ones.

    Symbolic links are followed, so that a directory has one name
    however it was reached. A running installation is listed under that
    name, and under two names it would be listed as two.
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
    """Reports whether a launcher has set the directory up as the data of an
    installation; see claim."""
    marker = data_dir / MARKER_FILE
    try:
        if marker.is_symlink() or not marker.is_file():
            return False
        with open(marker, encoding='utf-8', errors='replace') as file:
            return file.readline().rstrip('\n') == _MARKER_LINE
    except OSError:
        return False


def _held_already(data_dir: pathlib.Path) -> List[str]:
    """Returns the names in the directory that an installation would write
    under.

    Those are the names it keeps its data under and delete_data deletes,
    the record of its launcher, and the locks its server writes its
    process into.
    """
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
    """Writes the mark without writing to, or replacing, anything that is
    there.

    The text is written to a new file of a name of its own, which is then
    given the mark's name as a second name: whole or not at all, and only
    if nothing has that name.

    Raises:
      InstanceError: If something that is not the mark has its name.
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
            # A file system without second names for a file. Made under its
            # own name then, and still only if nothing has it.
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
    """Sets a directory up as the data of an installation, or finds that it is
    one already.

    What an installation keeps in its data directory is deleted with its
    data: the database and the directories named artifacts, logs and
    runtime. A directory is therefore only set up while it holds none of
    those names, nor the few others an installation writes under. One that does, and was not set up by a launcher before,
    holds somebody else's files under them: a project that has a logs
    directory of its own, say. Setting it up would make those the
    installation's, to write into and later to delete.

    The mark is what delete_data goes by. It is written once and stays for
    good, like the lock files.

    Args:
      data_dir: The data directory, as resolve_data_dir returns it.
      mark: Whether to write the mark. Without it the directory is only
        checked, which a launcher does before it creates anything in it.

    Raises:
      InstanceError: If the directory holds what an installation would keep
        there and was not set up as one.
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
    """Holds the data directory for one launcher, from before it looks at what
    is there until its servers have stopped.

    Two launchers started together over one directory would otherwise
    both find no installation recorded, and both start a worker over the
    same database. The operating system releases the lock when the
    launcher ends, however it ends.

    Yields:
      The open file the lock is on. A process that is started with it holds
      the directory as well, for as long as it keeps the file open; see
      recording.

    Raises:
      InstanceError: If another launcher holds the directory.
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


# What ps is asked for a start time with. It prints the time in the time zone
# and the language of its environment, and a start time is recorded by one
# process to be compared by another, which can have another TZ. Every start
# time is therefore read this way, here and in _RECORD_THEN_RUN.
_START_TIME_ENVIRONMENT = {'TZ': 'UTC', 'LC_ALL': 'C'}

# Run by sh with the file to record in, the launch ID and the command of the
# server. The process ID is that of the server to be: exec keeps it. Where ps
# cannot tell the start time, the record is without one, as the launcher's
# is: a later start then cannot tell whether a process with the ID is the
# server, and stops nothing.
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
    """Returns a command that runs a server in a process that has recorded
    itself first.

    A launcher records each server once it has started it, and can die in
    between. The server would then run with nothing that says whose it is.
    So the process records itself, its ID, its start time and the launch it
    belongs to, and only then becomes the server; if it cannot, it ends. A
    server that runs is one the next start can find, whatever became of the
    launcher: see stop_orphans.

    That leaves the moment in which the process exists and has not recorded
    itself yet. It is to be started with the file from exclusive as its
    standard input. It then holds the data directory itself until it has
    made its record, which is when it turns to the server and lets go of
    the file: until then no other launcher gets to look at the directory.

    Args:
      command: The command of the server.
      record: The file the process records itself in; see server_record.
      launch_id: The launch ID of the launcher that starts the server.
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
    """Returns the file in which a server of the installation records itself.

    It is not in the data directory, which can be a directory that holds
    other things as well, under any name: a file there could be somebody
    else's. It is where this user's running installations are listed,
    which is the launcher's alone, beside the registration of the
    installation and named after it, so that the records of one
    installation are not taken for those of another.

    Args:
      data_dir: The data directory, as resolve_data_dir returns it.
      server: One of SERVERS.
      directory: The directory of the record, for that of a launcher with
        another environment than this process; see records_directory. Its
        own by default.
    """
    name = f'{_registration(data_dir).name}.{server}'
    return (directory or records_directory()) / name


def records_directory() -> pathlib.Path:
    """Returns where the servers that this process starts record themselves.

    A launcher records this with its launch, before it starts a server:
    it depends on XDG_STATE_HOME and on the home directory, which the
    next launcher over the same data need not share.
    """
    return state_dir() / 'instances'


def _record_directories(record: Optional['Instance']) -> List[pathlib.Path]:
    """Returns where the servers of a launch may have recorded themselves:
    where its launcher recorded that they do, and where those of this
    process do, for a launch that was recorded without."""
    directories = [records_directory()]
    # Only the directory is taken from the launcher's record, which is in
    # the data directory and can be anybody's to write. The names in it
    # are those of server_record.
    if record is not None and os.path.isabs(record.records):
        directories.insert(0, pathlib.Path(record.records))
    return list(dict.fromkeys(directories))


def _self_recorded(
    data_dir: pathlib.Path, record: 'Instance'
) -> List[Dict[str, Any]]:
    """Returns the servers of a launch as they recorded themselves, each as
    {'pid': ..., 'started': ...}; see recording.

    Args:
      data_dir: The data directory.
      record: What the launcher of the launch recorded.
    """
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
    """Returns when a process started, as ``ps`` prints it in UTC.

    A process ID is reused by the operating system; together with its
    start time it names one process. Returns '' when the process does
    not exist or cannot be inspected.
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
    # A record without a start time is from an older version: the ID alone
    # has to do.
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
    # The server processes the launcher started, each as
    # {'pid': ..., 'started': ...}. They outlive a launcher that is killed.
    servers: List[Dict[str, Any]] = dataclasses.field(default_factory=list)
    # False while the servers are still starting.
    ready: bool = True
    # Identifies this start of the installation. It is recorded before any
    # server is started and given to the API server, which writes it into
    # its lock: a server that holds the lock with this ID was started by
    # this launcher, also if the launcher died before recording it.
    launch_id: str = ''
    # The directory in which the servers of this launch record themselves;
    # see server_record. It is outside the data directory, and where
    # depends on the environment of the launcher. The next launcher, which
    # can have another, finds the records by this.
    records: str = ''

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
    """Holds the list of running installations while it is changed.

    A launcher registers itself after it has written its record. A
    command that reads the list removes the registration of a launcher
    that is gone, and a new launcher over the same data registers under
    the same name. Both do so holding this, so that the removal cannot
    follow a look that the new launcher has since made untrue.
    """
    directory = state_dir()
    directory.mkdir(parents=True, exist_ok=True)
    with open(directory / 'instances.lock', 'a+') as handle:
        fcntl.flock(handle, fcntl.LOCK_EX)
        # Closing the file releases the lock.
        yield


def write_instance(data_dir: pathlib.Path, instance: Instance) -> None:
    """Records the installation for other commands to find."""
    target = data_dir / INSTANCE_FILE
    temporary = data_dir / (INSTANCE_FILE + '.tmp')
    temporary.write_text(instance.to_json())
    os.replace(temporary, target)
    # Lets "kfp local env" find an installation whose data directory it
    # was not told.
    registration = _registration(data_dir)
    registration.parent.mkdir(parents=True, exist_ok=True)
    with _registrations():
        registration.write_text(str(data_dir))


def remove_instance(data_dir: pathlib.Path) -> List[pathlib.Path]:
    """Removes what a launcher recorded of the installation over the data
    directory, and what its servers recorded of themselves.

    Returns:
      Records of servers that could not be removed from where a launcher
      with another environment had them: a directory that is not where
      this process has its own. Nothing looks for them once that
      launcher's record is gone, so they are left, for the caller to say
      so. Whatever else cannot be removed is an error.
    """
    # Read before it goes: it says where the servers recorded themselves.
    launched = read_record(data_dir)
    for record in (data_dir / INSTANCE_FILE, _registration(data_dir)):
        try:
            record.unlink()
        except FileNotFoundError:
            pass
    # What the servers recorded of themselves goes with the launcher's
    # record, which is what says that they are to be looked for. These are
    # files of this installation among the launcher's own, written by
    # nothing but its servers.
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
    """Returns the installation running over the data directory, if any.

    A record left behind by a launcher that no longer exists is ignored.
    """
    record = read_record(data_dir)
    if record is None or not _is_process(record.pid, record.started):
        return None
    return record


def _unregister_unless_running(
    registration: pathlib.Path,
) -> Optional[Instance]:
    """Removes the registration of an installation that no longer runs.

    Looks again first, holding the list: a launcher may have started over
    the same data, and registered itself, since the caller looked.

    Returns:
      The installation, if one is running after all.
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
    """Returns this user's running installations, wherever their data is.

    The SDK calls this as well, for a client that is given ``host='local'``
    (``kfp.client.local_installation``), and reads the ``api_endpoint``,
    ``ui_endpoint``, ``data_dir`` and ``ready`` of what it returns.
    """
    found = []
    listed = set()
    try:
        registrations = sorted((state_dir() / 'instances').iterdir())
    except FileNotFoundError:
        return found
    for registration in registrations:
        # Beside the registrations are the records that servers make of
        # themselves, each named after its installation's registration with
        # the server added; see server_record. Read as a registration, one
        # would name no installation, and be removed for it.
        if '.' in registration.name:
            continue
        try:
            registered = registration.read_text()
        except OSError:
            continue
        # A registration is written in place, and read here without holding
        # the list, so it can be empty: its launcher is writing it. An empty
        # one names no directory. As a path it would name the current one,
        # which can be the data of another installation.
        running = (
            read_instance(pathlib.Path(registered)) if registered else None
        )
        if running is None:
            # Left by a launcher that could not clean up, or read while it
            # was written: looked at again holding the list.
            running = _unregister_unless_running(registration)
        if running is None:
            continue
        # Registered under a second name, through a symbolic link, it is
        # still one installation. It is told apart by where it was found
        # to be, not by what the registration said above: read while it
        # was being written, that was empty, and the same for every
        # installation read so.
        directory = os.path.realpath(running.data_dir)
        if directory not in listed:
            listed.add(directory)
            found.append(running)
    return found


def find_instance(
    data_dir: Optional[str],
    start: str = 'Start one with "kfp local ui" or "kfp local server".',
) -> Instance:
    """Returns the running installation a command is meant for.

    With a data directory, the one over it. Without, the only one running.

    Args:
      data_dir: The data directory the command names, if it names one.
      start: What to tell the user when none is running.

    Raises:
      InstanceError: If none is running, if it is still starting, or if
        several are and the command does not say which.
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


def stop_orphans(data_dir: pathlib.Path, timeout: float = 15.0) -> List[int]:
    """Stops servers that a launcher which no longer exists left running.

    A launcher that is killed cannot stop its servers. They would keep the
    ports and, worse, the database, which a second set of servers must not
    share. Only a process whose recorded start time matches is touched: a
    server that has ended leaves its ID to another process. Where the
    system has a handle on a process itself, the signals go through one
    that was seen to be on the recorded process; elsewhere the start time
    is looked at again before each signal. A process that has the ID of a
    server and cannot be told to be it, or not to be it, is not sent
    anything, and the start is refused.

    The record is not removed here. It is what the next start finds them
    by if one of them is still there, and it says which launch a server
    belongs to that the launcher did not get to record: the caller removes
    it once stop_unrecorded_server has stopped that one too.

    Returns:
      The IDs of the processes that were stopped.

    Raises:
      InstanceError: If a server is still there after it was killed, or if
        it cannot be told whether a process is one of the servers.
    """
    record = read_record(data_dir)
    if record is None or _is_process(record.pid, record.started):
        return []
    # Those the launcher recorded, and those it started and did not get to
    # record, which recorded themselves. A server is in both as a rule, and
    # then the entry with a start time counts: the launcher records a server
    # without one where it could not read it.
    servers: Dict[int, Dict[str, Any]] = {}
    for server in (
        *_self_recorded(data_dir, record),
        *record.servers,
    ):
        if server.get('started') or server['pid'] not in servers:
            servers[server['pid']] = server
    recorded: List[_Orphan] = []
    try:
        # The handle of each is opened before the first look at whose the
        # process is, so that what is seen is the process the handle is on.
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
        # Also those that cannot be told to be the servers: they are not
        # sent anything, and are not taken for gone either.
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
    """Returns the file the API server over the data directory holds while it
    executes runs.

    The lock is beside the database, which is what two servers must not
    share. The server follows the symbolic links in the database's name
    first, so that a database reached under two names has one lock: when
    metadata.sqlite is a link, the lock is beside what it leads to. This
    names the file by the same rules, those of ResolveWorkerLockPath in
    backend/src/apiserver/kfpruntime/lock.go; see _resolve_name. A link to a
    database that does not exist yet is followed too, so that the lock is
    in one place before the database is made and after.

    Args:
      data_dir: The data directory, as resolve_data_dir returns it.
    """
    return _beside_the_database(data_dir, _WORKER_LOCK_SUFFIX)


def use_lock_path(data_dir: pathlib.Path) -> pathlib.Path:
    """Returns the file that every process with the installation's database
    open holds a shared lock on.

    A server takes that lock before it opens the database, and does not
    start when it is refused. That is so while somebody holds the file
    alone, which is what delete_data does: it gets the file only when no
    process has the database open, and none opens it meanwhile. That
    includes an API server that leaves its runs to an independent worker,
    which holds no worker lock.

    The file is beside the database and named as the worker lock is, by
    ResolveDatabaseUsePath in backend/src/apiserver/kfpruntime; see
    worker_lock_path.

    Args:
      data_dir: The data directory, as resolve_data_dir returns it.
    """
    return _beside_the_database(data_dir, _USE_LOCK_SUFFIX)


def _beside_the_database(data_dir: pathlib.Path, suffix: str) -> pathlib.Path:
    """Returns the name of the database, with the symbolic links in it followed
    as the API server follows them, and the suffix added."""
    return pathlib.Path(_resolve_name(str(data_dir / DATABASE)) + suffix)


# How many links are followed in one name. That is well above what an
# operating system follows when it opens a file, so that every name a
# database can be opened by has its links followed to the end.
_MAX_LINK_HOPS = 255


def _resolve_name(name: str) -> str:
    """Returns a path with the symbolic links in it followed, also those that
    lead to something that does not exist yet.

    This is resolveName in backend/src/apiserver/kfpruntime/lock.go, step
    for step: the two have to give the same name for the same path, since
    that name is where the server and the launcher look for the same lock.

    The name is walked one part at a time from the root, a relative one
    from the working directory, as the operating system walks it. A part
    that is a link is replaced by what the link names, and the walk goes on
    through that. A ".." goes up from where the walk is by then, which
    after a link is not where the name as written would have it, whether
    the ".." is in a link's target or in the name itself. A part
    that does not exist is kept as it is named. For a file that exists the
    result is its real path.

    Raises:
      InstanceError: If the name cannot be followed to an end: its links
        lead back to themselves, which more than _MAX_LINK_HOPS of them
        are taken for, or a part of it cannot be looked at. No lock is
        named after such a name. It would be the name as it was written,
        and the same database reached another way would have another lock;
        the server does not start over it either.
    """
    # Made absolute without tidying it: a ".." written in the name is for
    # the walk to take, like one that a link's target brings.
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
            # Not being able to look is not the same as nothing being
            # there: what is there may be a link.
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
    """Returns the parts of a path between its separators, without the empty
    ones and the ones that mean "here"."""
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
    data_dir: pathlib.Path, launch_id: str, timeout: float = 15.0
) -> Optional[int]:
    """Stops the API server a dead launcher started and did not record.

    A launcher that dies right after starting the API server, before
    recording its process ID, leaves a server that the record does not
    list. The server itself holds a lock for as long as it runs, with its
    process ID and the ID of the launch it belongs to. The dead launcher
    recorded that launch ID before it started anything.

    A server is only stopped when its launch ID is the one a dead launcher
    recorded. Anything else that holds the lock, such as a server someone
    started by hand over the same data, is not this command's to stop: the
    start is refused instead.

    Args:
      data_dir: The data directory, which the caller holds.
      launch_id: The launch ID in the record of a launcher that no longer
        runs, or '' when there is no such record.

    Returns:
      The ID of the process that was stopped, or None if there was none.

    Raises:
      InstanceError: If a server holds the lock that no dead launcher is
        known to have started, or if the server does not stop.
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
    """Returns every name a server over the data directory can come to know one
    of its locks by while the data is deleted.

    That is the lock as it is named now, and the lock beside the database's
    own name in the data directory. The two differ when the database is a
    link: the lock is beside what the link leads to, and once the link is
    deleted a server that starts looks beside the name itself.

    Args:
      suffix: What the lock adds to the name of the database.
    """
    beside_the_name = data_dir / (DATABASE + suffix)
    return list(
        dict.fromkeys((_beside_the_database(data_dir, suffix), beside_the_name))
    )


@contextlib.contextmanager
def _as_worker(data_dir: pathlib.Path, lock: pathlib.Path) -> Iterator[None]:
    """Holds a worker lock of the installation, as the API server does while it
    runs, so that none can start to execute runs over the database meanwhile.

    Raises:
      InstanceError: If a server holds it.
    """
    # As the server makes it: the lock of a database that a link names and
    # that is still to be made is where the database will be, in a
    # directory that may not be there yet either.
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
        # The holder, as the server records it, for a server that is started
        # meanwhile and says who is in its way.
        handle.truncate(0)
        handle.write(f'{os.getpid()}\n\n')
        handle.flush()
        # Closing the file gives the lock back.
        yield


@contextlib.contextmanager
def _with_the_database_closed(
    data_dir: pathlib.Path, lock: pathlib.Path
) -> Iterator[None]:
    """Holds a use lock of the installation alone, which is possible only while
    no process has the database open, and keeps any from opening it; see
    use_lock_path.

    Raises:
      InstanceError: If a process has the database open.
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
    """Returns how many task attempts the database has in flight.

    The API server keeps a row for each attempt from its launch until it is
    released, in the table _ATTEMPTS_IN_FLIGHT. A database without the
    table, or no database at all, has none.

    The database is opened for reading only, and closed again before this
    returns. SQLite makes files of its own beside a database that it reads,
    which for a database that a link leads to is not in the data directory;
    those that this look made are removed after it. What had one of those
    names before, be it a link that leads nowhere, was not made by it, and
    stays.

    Args:
      data_dir: The data directory, held as delete_data holds it: no
        process of Kubeflow Pipelines has the database open.

    Raises:
      InstanceError: If the database cannot be read, or cannot be looked
        at to see whether it is there. That it is there says that tasks
        may be in flight, and nothing says that they are not.
    """
    database = data_dir / DATABASE
    # Where the links in its name lead, which is where SQLite puts its
    # files, and a name that SQLite opens however many links there were.
    real = _resolve_name(str(database))
    try:
        os.stat(real)
    except FileNotFoundError:
        # Not made yet, where its name is or where a link says it will be.
        # Nothing else counts for no database: not being able to look does
        # not say that nothing is there.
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
    """Deletes what an installation that is not running keeps: its database,
    artifacts and logs.

    It goes about it as a start does. It holds the data directory, which a
    launcher holds from before it looks at what is there until its servers
    have stopped, and the worker lock, which an API server holds while it
    executes runs, whoever started it. Both are held until everything is
    deleted, so that neither can start over data that is on its way out.
    A server that executes no runs holds no worker lock and has the
    database open all the same, so the lock that every process with the
    database open shares is held as well, alone; see use_lock_path. These
    locks are held under each name a server can know them by meanwhile;
    see _lock_names.

    The lock files are what that rests on, and they stay, in a directory
    that is otherwise empty. Deleted, a lock no longer keeps out a process
    that opened the file a moment before, nor one that makes the file anew.
    A database that is a link is deleted as that: what it leads to stays.

    Stopping the server leaves running tasks running, for the next start to
    pick up, and only the database says which containers and processes are
    theirs. Each task attempt has a directory under runtime/staging from its
    start until it is released; while there is one, nothing is deleted. Nor
    while the database itself has an attempt in flight, which it also has
    for a server that stages its tasks somewhere else; see
    _attempts_in_flight.

    A directory is only taken for a data directory when a launcher has set
    it up as one, which leaves its mark there for good; see claim. A lock
    file is no such evidence: anything can leave a file named lock. And
    only what an installation keeps is deleted from it: a directory that
    was given by mistake keeps everything, and one that holds other things
    beside an installation keeps those.

    Args:
      data_dir: The data directory, as resolve_data_dir returns it.

    Raises:
      InstanceError: If no launcher has set the directory up, if a
        launcher or a server holds the data or has its database open, if a
        launcher that was killed may have left servers running, if tasks
        have not been released or the database cannot be read to see
        that, or if the database is a link into a directory that would be
        deleted.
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
            # No launcher holds the directory, so the one on record is gone,
            # and the record is how the next start finds what it left.
            raise InstanceError(
                f'A "kfp local" over {data_dir} ended without stopping its '
                'servers, which may still be running. Start it again, which '
                'stops them, and stop it. Then delete the data.'
            )
        # Named before the database goes, which the first is named by, and
        # taken in this order by whoever deletes.
        worker_locks = _lock_names(data_dir, _WORKER_LOCK_SUFFIX)
        use_locks = _lock_names(data_dir, _USE_LOCK_SUFFIX)
        for lock in (*worker_locks, *use_locks):
            for name in _KEPT_BY_AN_INSTALLATION:
                if data_dir / name not in lock.parents:
                    continue
                # A lock keeps out who opens its file. Deleted with the
                # directory, held or not, it would be made anew by a server
                # that had named it before the link to the database went.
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
            # That directory is where a server of the launcher stages its
            # tasks. A server that somebody else started over the database
            # can stage them anywhere; what it has in flight is in the
            # database all the same.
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
            # The database goes first, as it is the first of them. Until
            # then a server names its lock through it; afterwards only by
            # the name in the data directory. Both locks are held, and
            # neither file is among what is deleted.
            for name in _KEPT_BY_AN_INSTALLATION:
                entry = data_dir / name
                if entry.is_dir() and not entry.is_symlink():
                    shutil.rmtree(entry)
                else:
                    entry.unlink(missing_ok=True)


def _exists(pid: int) -> bool:
    """Reports whether a process is still running.

    A process that has exited keeps its ID until its parent collects its
    exit status, and takes signals meanwhile, without effect. It holds
    no port and no lock any more, so it counts as gone.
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
    """Says whether the process that was recorded is still there.

    Returns:
      True if it is. False if it is gone, also when another process has its
      ID by now. None if that cannot be told: a process has the ID, and its
      start time was not recorded or cannot be read.
    """
    if not _exists(pid):
        return False
    if not started:
        return None
    now = process_start_time(pid)
    if not now:
        return None
    return now == started


# A handle on a process itself, which Linux has as a pidfd and macOS has
# not: a signal sent through it reaches that process or none, whatever has
# become of its ID.
_pidfd_open = getattr(os, 'pidfd_open', None)
_pidfd_send_signal = getattr(signal, 'pidfd_send_signal', None)


# Why a system that has the two functions gives no handle all the same: a
# kernel from before there were any, and a filter on system calls that lets
# none be asked for, which is how a container is kept from it. pidfd_open
# itself refuses nobody for lack of permission.
_NO_HANDLES = (errno.ENOSYS, errno.EPERM)


def _handle_on(pid: int) -> Optional[int]:
    """Returns a handle on the process that has the ID now, or None where the
    system has no such handles.

    Raises:
      ProcessLookupError: If no process has the ID.
      OSError: If the system has handles and gave none, for whatever
        other reason. Going by the ID then would bring back the moment
        between the look at a process and the signal to it.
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
    """A server that a launcher which no longer exists recorded, or that
    recorded itself."""

    pid: int
    # When it started, as recorded: with the ID, what it is told by.
    started: str
    # A handle on the process that had the ID when stop_orphans began, if
    # the system has such handles.
    handle: Optional[int]
    # Whether the process was seen to be the recorded one. With a handle,
    # that was the process the handle is on, and stays so.
    known: bool = False

    def is_still_there(self) -> bool:
        """Says whether the server may still be there: False only when it is
        gone, also when another process has its ID by now."""
        still = _is_recorded_process(self.pid, self.started)
        self.known = self.known or bool(still)
        return still is not False

    def send(self, signum: int) -> bool:
        """Sends a signal to the server and to no other process.

        With a handle, the signal goes through it once the process it is
        on was seen to be the server. Without, the process that has the ID
        is looked at right before the signal, which leaves the moment
        between the two.

        Returns:
          Whether the signal was sent.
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


def free_port(preferred: int, taken: Collection[int] = ()) -> int:
    """Returns the preferred loopback port, or a free one if it is taken.

    Args:
      preferred: The port to return when nothing listens on it.
      taken: Ports that nothing listens on yet and that are not to be
        returned, because another listener of the installation has been
        given them.
    """
    if preferred not in taken:
        port = _bind(preferred)
        if port is not None:
            return port
    # The system picks a port nothing listens on. That can be one it
    # picked a moment ago, since nothing listens on that either.
    for _ in range(16):
        port = _bind(0)
        if port is not None and port not in taken:
            return port
    raise InstanceError('No free port is available on 127.0.0.1.')


def port_is_free(port: int) -> bool:
    return _bind(port) is not None
