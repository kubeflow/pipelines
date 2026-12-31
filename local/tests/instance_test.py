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

import dataclasses
import errno
import fcntl
import os
import pathlib
import shlex
import shutil
import signal
import socket
import sqlite3
import subprocess
import sys
import time
from typing import Any, Dict, List, Optional, Sequence

import pytest
from kfp_local import instance


def test_default_data_dir_follows_xdg(
    monkeypatch: pytest.MonkeyPatch, tmp_path: pathlib.Path
) -> None:
    monkeypatch.setenv('XDG_DATA_HOME', str(tmp_path))
    assert instance.default_data_dir() == tmp_path / 'kfp-local'

    # A relative XDG_DATA_HOME is invalid by the specification and ignored.
    monkeypatch.setenv('XDG_DATA_HOME', 'relative')
    monkeypatch.setattr(pathlib.Path, 'home', lambda: tmp_path / 'home')
    assert instance.default_data_dir() == (
        tmp_path / 'home' / '.local' / 'share' / 'kfp-local'
    )


def test_resolve_data_dir_is_absolute(
    monkeypatch: pytest.MonkeyPatch, tmp_path: pathlib.Path
) -> None:
    monkeypatch.chdir(tmp_path)
    resolved = instance.resolve_data_dir('data')
    assert resolved.is_absolute()
    assert resolved == pathlib.Path(os.getcwd()) / 'data'


# On macOS, /tmp links to /private/tmp.
def test_a_data_dir_has_one_name_however_it_is_reached(
    tmp_path: pathlib.Path,
) -> None:
    real = tmp_path / 'real'
    real.mkdir()
    (tmp_path / 'link').symlink_to(real)

    assert instance.resolve_data_dir(str(tmp_path / 'link')) == real.resolve()
    assert instance.resolve_data_dir(str(real)) == real.resolve()
    # What does not exist yet is named through the links above it.
    assert (
        instance.resolve_data_dir(str(tmp_path / 'link' / 'new'))
        == real.resolve() / 'new'
    )


@pytest.mark.parametrize('name', ['50%', 'run#1', 'what?'])
def test_resolve_data_dir_rejects_what_an_artifact_uri_cannot_carry(
    tmp_path: pathlib.Path, name: str
) -> None:
    with pytest.raises(instance.InstanceError, match='artifact locations'):
        instance.resolve_data_dir(str(tmp_path / name))


def test_instance_file_round_trip(tmp_path: pathlib.Path) -> None:
    assert instance.read_instance(tmp_path) is None

    running = instance.Instance(
        pid=os.getpid(),
        api_endpoint='http://127.0.0.1:3002',
        ui_endpoint=None,
        data_dir=str(tmp_path),
    )
    instance.write_instance(tmp_path, running)
    assert instance.read_instance(tmp_path) == running

    instance.remove_instance(tmp_path)
    assert instance.read_instance(tmp_path) is None
    # Removing what is already gone is not an error.
    instance.remove_instance(tmp_path)


def test_instance_file_of_a_dead_process_is_ignored(
    tmp_path: pathlib.Path,
) -> None:
    finished = subprocess.Popen([sys.executable, '-c', 'pass'])
    finished.wait()
    instance.write_instance(
        tmp_path,
        instance.Instance(
            pid=finished.pid,
            api_endpoint='http://127.0.0.1:3002',
            ui_endpoint=None,
            data_dir=str(tmp_path),
        ),
    )
    assert instance.read_instance(tmp_path) is None


def _record(
    data_dir: pathlib.Path,
    pid: int,
    *,
    api_endpoint: str = 'http://127.0.0.1:3002',
    started: str = '',
    servers: Sequence[Dict[str, Any]] = (),
    ready: bool = True,
) -> instance.Instance:
    return instance.Instance(
        pid=pid,
        api_endpoint=api_endpoint,
        ui_endpoint=None,
        data_dir=str(data_dir),
        started=started,
        servers=list(servers),
        ready=ready,
    )


# Process IDs are reused, so the start time must match too.
def test_another_process_with_the_recorded_id_is_not_the_launcher(
    tmp_path: pathlib.Path,
) -> None:
    started = instance.process_start_time(os.getpid())
    assert started, 'ps is needed to tell processes with the same ID apart'

    instance.write_instance(
        tmp_path, _record(tmp_path, os.getpid(), started=started)
    )
    assert instance.read_instance(tmp_path) is not None

    instance.write_instance(
        tmp_path,
        _record(tmp_path, os.getpid(), started='Mon Jan  1 00:00:00 2001'),
    )
    assert instance.read_instance(tmp_path) is None
    assert instance.read_record(tmp_path) is not None


def test_find_instance_needs_to_be_told_which_of_several(
    tmp_path: pathlib.Path,
) -> None:
    with pytest.raises(instance.InstanceError, match='No local installation'):
        instance.find_instance(None)

    first, second = tmp_path / 'first', tmp_path / 'second'
    for data_dir, port in ((first, 3002), (second, 3003)):
        data_dir.mkdir()
        instance.write_instance(
            data_dir,
            _record(
                data_dir, os.getpid(), api_endpoint=f'http://127.0.0.1:{port}'
            ),
        )

    with pytest.raises(instance.InstanceError) as ambiguous:
        instance.find_instance(None)
    assert '2 local installations are running' in str(ambiguous.value)
    # As they can be pasted into a shell, also with a space in them.
    for data_dir in (first, second):
        assert f'--data-dir {shlex.quote(str(data_dir))}' in str(
            ambiguous.value
        )
    assert (
        instance.find_instance(str(second)).api_endpoint
        == 'http://127.0.0.1:3003'
    )

    # The only one left needs no naming, wherever its data is.
    instance.remove_instance(first)
    assert instance.find_instance(None).data_dir == str(second)

    with pytest.raises(instance.InstanceError, match='is running over'):
        instance.find_instance(str(first))


# A stale registration under a link's name must not duplicate the installation.
def test_an_installation_registered_under_two_names_is_listed_once(
    tmp_path: pathlib.Path,
) -> None:
    real = tmp_path / 'real'
    real.mkdir()
    link = tmp_path / 'link'
    link.symlink_to(real)
    running = _record(real, os.getpid())
    instance.write_instance(link, running)
    instance.write_instance(real, running)

    assert instance.running_instances() == [running]
    assert instance.find_instance(None) == running


# Registrations can be empty while being written. They must not be read as the
# current directory, nor merged with each other.
@pytest.mark.parametrize('current_directory', ['.', 'first'])
def test_installations_whose_registrations_were_read_empty_are_all_listed(
    tmp_path: pathlib.Path,
    own_state: pathlib.Path,
    monkeypatch: pytest.MonkeyPatch,
    current_directory: str,
) -> None:
    first, second = tmp_path / 'first', tmp_path / 'second'
    for data_dir, port in ((first, 3002), (second, 3003)):
        data_dir.mkdir()
        instance.write_instance(
            data_dir,
            _record(
                data_dir, os.getpid(), api_endpoint=f'http://127.0.0.1:{port}'
            ),
        )
    registrations = own_state / 'kfp-local' / 'instances'
    read_text = pathlib.Path.read_text
    read_empty = set()

    def empty_at_first(path: pathlib.Path, *args: Any, **kwargs: Any) -> str:
        if path.parent == registrations and path not in read_empty:
            read_empty.add(path)
            return ''
        return read_text(path, *args, **kwargs)

    monkeypatch.setattr(pathlib.Path, 'read_text', empty_at_first)
    # Where an empty registration would point.
    monkeypatch.chdir(tmp_path / current_directory)

    listed = sorted(found.data_dir for found in instance.running_instances())
    assert listed == [str(first), str(second)]
    assert len(read_empty) == 2

    read_empty.clear()
    with pytest.raises(instance.InstanceError) as ambiguous:
        instance.find_instance(None)
    assert '2 local installations are running' in str(ambiguous.value)


def test_an_installation_that_is_still_starting_is_not_handed_out(
    tmp_path: pathlib.Path,
) -> None:
    instance.write_instance(
        tmp_path, _record(tmp_path, os.getpid(), ready=False)
    )
    with pytest.raises(instance.InstanceError, match='still starting'):
        instance.find_instance(None)


def test_a_launcher_that_is_gone_is_no_longer_listed(
    tmp_path: pathlib.Path, own_state: pathlib.Path
) -> None:
    finished = subprocess.Popen([sys.executable, '-c', 'pass'])
    finished.wait()
    instance.write_instance(tmp_path, _record(tmp_path, finished.pid))
    assert list((own_state / 'kfp-local' / 'instances').iterdir())

    assert instance.running_instances() == []
    assert not list((own_state / 'kfp-local' / 'instances').iterdir())


# A new launcher's registration must survive the removal of a stale one with the
# same name.
def test_a_launcher_that_registers_while_the_list_is_read_stays_listed(
    tmp_path: pathlib.Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    finished = subprocess.Popen([sys.executable, '-c', 'pass'])
    finished.wait()
    instance.write_instance(tmp_path, _record(tmp_path, finished.pid))
    replacement = _record(
        tmp_path, os.getpid(), api_endpoint='http://127.0.0.1:4000'
    )
    read_instance = instance.read_instance

    def read_before_the_replacement_starts(
        data_dir: pathlib.Path,
    ) -> Optional[instance.Instance]:
        found = read_instance(data_dir)
        monkeypatch.setattr(instance, 'read_instance', read_instance)
        instance.write_instance(tmp_path, replacement)
        return found

    monkeypatch.setattr(
        instance, 'read_instance', read_before_the_replacement_starts
    )

    assert instance.running_instances() == [replacement]
    assert instance.running_instances() == [replacement]


def _sleeper() -> subprocess.Popen:
    return subprocess.Popen(
        [sys.executable, '-c', 'import time; time.sleep(120)']
    )


def test_stop_orphans_stops_what_a_dead_launcher_left(
    tmp_path: pathlib.Path,
) -> None:
    finished = subprocess.Popen([sys.executable, '-c', 'pass'])
    finished.wait()
    orphan, bystander = _sleeper(), _sleeper()
    try:
        instance.write_instance(
            tmp_path,
            _record(
                tmp_path,
                finished.pid,
                started='Mon Jan  1 00:00:00 2001',
                servers=[
                    {
                        'pid': orphan.pid,
                        'started': instance.process_start_time(orphan.pid),
                    },
                    # The start time does not match, so it is left alone.
                    {
                        'pid': bystander.pid,
                        'started': 'Mon Jan  1 00:00:00 2001',
                    },
                ],
            ),
        )

        before = time.monotonic()
        assert instance.stop_orphans(tmp_path) == [orphan.pid]

        # The orphan is now this test's zombie, which must count as gone.
        assert time.monotonic() - before < 10
        assert orphan.wait(timeout=10) == -signal.SIGTERM
        assert bystander.poll() is None
        # The caller still needs the record's launch ID.
        assert instance.read_record(tmp_path) is not None
    finally:
        for process in (orphan, bystander):
            process.kill()
            process.wait()


# A process that was sent a kill may not be gone yet, so its record is kept.
def test_stop_orphans_keeps_the_record_of_a_server_that_does_not_stop(
    tmp_path: pathlib.Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    finished = subprocess.Popen([sys.executable, '-c', 'pass'])
    finished.wait()
    orphan = _sleeper()
    try:
        instance.write_instance(
            tmp_path,
            _record(
                tmp_path,
                finished.pid,
                started='Mon Jan  1 00:00:00 2001',
                servers=[
                    {
                        'pid': orphan.pid,
                        'started': instance.process_start_time(orphan.pid),
                    }
                ],
            ),
        )
        # As a process that is stuck in the kernel looks from outside.
        monkeypatch.setattr(instance, '_exists', lambda pid: True)
        monkeypatch.setattr(instance, '_KILL_GRACE_SECONDS', 0.2, raising=False)

        with pytest.raises(instance.InstanceError) as error:
            instance.stop_orphans(tmp_path, timeout=0.2)

        assert f'processes {orphan.pid}' in str(error.value)
        assert 'did not stop' in str(error.value)
        assert instance.read_record(tmp_path) is not None
    finally:
        orphan.kill()
        orphan.wait()


# A server holds the directory lock until it has recorded itself, so no launcher
# can miss it.
def test_a_server_holds_the_data_directory_until_it_has_recorded_itself(
    tmp_path: pathlib.Path,
) -> None:
    data_dir = instance.resolve_data_dir(str(tmp_path / 'data'))
    data_dir.mkdir()
    record = instance.server_record(data_dir, instance.API_SERVER)
    # Where the launcher has registered the installation by then.
    record.parent.mkdir(parents=True)
    # A ps that blocks, to hold the moment before the record is made.
    asked, let_go = tmp_path / 'asked', tmp_path / 'let-go'
    tools = tmp_path / 'tools'
    tools.mkdir()
    (tools / 'ps').write_text(
        '#!/bin/sh\n'
        f'touch {shlex.quote(str(asked))}\n'
        f'while [ ! -e {shlex.quote(str(let_go))} ]; do sleep 0.05; done\n'
        f'exec {shlex.quote(shutil.which("ps"))} "$@"\n'
    )
    (tools / 'ps').chmod(0o755)
    command = instance.recording(
        [sys.executable, '-c', 'import time; time.sleep(120)'],
        record,
        'the-launch',
    )
    # The launcher starts the process, and is gone the moment after.
    with instance.exclusive(data_dir) as held:
        server = subprocess.Popen(
            command,
            stdin=held,
            env={
                **os.environ,
                'PATH': f'{tools}{os.pathsep}{os.environ["PATH"]}',
            },
        )
    try:
        deadline = time.monotonic() + 30
        while not asked.exists():
            assert server.poll() is None and time.monotonic() < deadline
            time.sleep(0.05)
        assert not record.exists()
        with pytest.raises(
            instance.InstanceError, match='starting or stopping'
        ):
            with instance.exclusive(data_dir):
                pass

        let_go.touch()
        while not record.exists():
            assert server.poll() is None and time.monotonic() < deadline
            time.sleep(0.05)
        pid, started, launch = record.read_text().splitlines()
        assert int(pid) == server.pid
        assert started.strip() == instance.process_start_time(server.pid)
        assert launch == 'the-launch'

        # With its record made it becomes the server, and lets go.
        while True:
            try:
                with instance.exclusive(data_dir):
                    break
            except instance.InstanceError:
                assert time.monotonic() < deadline
                time.sleep(0.05)
        assert server.poll() is None
    finally:
        server.kill()
        server.wait()


def test_a_server_that_cannot_record_itself_does_not_start(
    tmp_path: pathlib.Path,
) -> None:
    ran = tmp_path / 'ran'
    server = subprocess.run(
        instance.recording(
            ['/bin/sh', '-c', f'touch {shlex.quote(str(ran))}'],
            tmp_path / 'no-such-directory' / 'apiserver',
            'the-launch',
        ),
        stdin=subprocess.DEVNULL,
        capture_output=True,
        text=True,
        check=False,
    )

    assert server.returncode == 70
    assert 'could not record itself' in server.stderr
    assert not ran.exists()


# Without ps, servers still start and record themselves, without a start time.
def test_a_server_starts_where_its_start_time_cannot_be_read(
    tmp_path: pathlib.Path,
) -> None:
    ran = tmp_path / 'ran'
    record = instance.server_record(tmp_path, instance.API_SERVER)
    record.parent.mkdir(parents=True)
    # A PATH with what the record takes, and no ps.
    tools = tmp_path / 'tools'
    tools.mkdir()
    (tools / 'mv').symlink_to(shutil.which('mv'))
    server = subprocess.run(
        instance.recording(
            [shutil.which('touch'), str(ran)], record, 'the-launch'
        ),
        stdin=subprocess.DEVNULL,
        env={'PATH': str(tools)},
        check=False,
    )

    assert server.returncode == 0
    assert ran.exists()
    pid, started, launch = record.read_text().splitlines()
    assert (started, launch) == ('', 'the-launch')
    launched = dataclasses.replace(
        _record(tmp_path, os.getpid()), launch_id='the-launch'
    )
    assert instance._self_recorded(tmp_path, launched) == [
        {'pid': int(pid), 'started': ''}
    ]


# Start times must match across time zones.
@pytest.mark.parametrize('recorded_by', ['the launcher', 'the server itself'])
def test_a_server_is_told_by_its_start_time_in_any_time_zone(
    tmp_path: pathlib.Path,
    monkeypatch: pytest.MonkeyPatch,
    recorded_by: str,
) -> None:
    finished = subprocess.Popen([sys.executable, '-c', 'pass'])
    finished.wait()
    there = {'TZ': 'America/New_York', 'LC_ALL': 'de_DE.UTF-8'}
    here = {'TZ': 'Asia/Tokyo', 'LC_ALL': 'C'}
    # The record of the launcher that was killed, and the list it is in.
    instance.write_instance(
        tmp_path,
        dataclasses.replace(
            _record(tmp_path, finished.pid, started='Mon Jan  1 00:00:00 2001'),
            launch_id='the-launch',
        ),
    )
    record = instance.server_record(tmp_path, instance.API_SERVER)
    if recorded_by == 'the server itself':
        server = subprocess.Popen(
            instance.recording(
                [sys.executable, '-c', 'import time; time.sleep(120)'],
                record,
                'the-launch',
            ),
            stdin=subprocess.DEVNULL,
            env={**os.environ, **there},
        )
    else:
        server = _sleeper()
    try:
        if recorded_by == 'the server itself':
            deadline = time.monotonic() + 30
            while not record.exists():
                assert server.poll() is None and time.monotonic() < deadline
                time.sleep(0.05)
        else:
            for name, value in there.items():
                monkeypatch.setenv(name, value)
            instance.write_instance(
                tmp_path,
                dataclasses.replace(
                    instance.read_record(tmp_path),
                    servers=[
                        {
                            'pid': server.pid,
                            'started': instance.process_start_time(server.pid),
                        }
                    ],
                ),
            )
        for name, value in here.items():
            monkeypatch.setenv(name, value)

        assert instance.stop_orphans(tmp_path) == [server.pid]
        assert server.wait(timeout=10) == -signal.SIGTERM
    finally:
        server.kill()
        server.wait()


# A record with a start time must not be replaced by one without.
def test_stop_orphans_goes_by_the_record_that_has_a_start_time(
    tmp_path: pathlib.Path,
) -> None:
    finished = subprocess.Popen([sys.executable, '-c', 'pass'])
    finished.wait()
    orphan = _sleeper()
    try:
        started = instance.process_start_time(orphan.pid)
        assert started
        instance.write_instance(
            tmp_path,
            dataclasses.replace(
                _record(
                    tmp_path,
                    finished.pid,
                    started='Mon Jan  1 00:00:00 2001',
                    # The launcher could not read the start time.
                    servers=[{'pid': orphan.pid, 'started': ''}],
                ),
                launch_id='the-launch',
            ),
        )
        # As the server recorded itself.
        instance.server_record(tmp_path, instance.UI_SERVER).write_text(
            f'{orphan.pid}\n{started}\nthe-launch\n'
        )

        assert instance.stop_orphans(tmp_path) == [orphan.pid]
        assert orphan.wait(timeout=10) == -signal.SIGTERM
    finally:
        orphan.kill()
        orphan.wait()


def _ignoring_requests_to_stop() -> subprocess.Popen:
    process = subprocess.Popen(
        [
            sys.executable,
            '-c',
            'import signal, time\n'
            'signal.signal(signal.SIGTERM, signal.SIG_IGN)\n'
            'print("ready", flush=True)\n'
            'time.sleep(120)',
        ],
        stdout=subprocess.PIPE,
    )
    assert process.stdout.readline() == b'ready\n'
    return process


# The process ID may be reused between the stop request and the kill, so the
# start time is checked again.
@pytest.mark.parametrize(
    'start_time_by_then, stopped',
    [('Tue Jan  2 00:00:00 2001', True), ('', False)],
    ids=['another process has the ID', 'the start time cannot be read'],
)
def test_stop_orphans_kills_only_the_process_that_was_recorded(
    tmp_path: pathlib.Path,
    monkeypatch: pytest.MonkeyPatch,
    start_time_by_then: str,
    stopped: bool,
) -> None:
    finished = subprocess.Popen([sys.executable, '-c', 'pass'])
    finished.wait()
    # The ID passes to another process once the orphan is asked to stop.
    process = _ignoring_requests_to_stop()
    try:
        instance.write_instance(
            tmp_path,
            _record(
                tmp_path,
                finished.pid,
                started='Mon Jan  1 00:00:00 2001',
                servers=[
                    {
                        'pid': process.pid,
                        'started': instance.process_start_time(process.pid),
                    }
                ],
            ),
        )
        sent = []
        kill = os.kill

        def kill_and_note(pid: int, signum: int) -> None:
            if pid == process.pid and signum:
                sent.append(signum)
            kill(pid, signum)

        start_time = instance.process_start_time

        def start_time_as_it_is_by_then(pid: int) -> str:
            if pid == process.pid and sent:
                return start_time_by_then
            return start_time(pid)

        monkeypatch.setattr(os, 'kill', kill_and_note)
        monkeypatch.setattr(
            instance, 'process_start_time', start_time_as_it_is_by_then
        )
        monkeypatch.setattr(instance, '_KILL_GRACE_SECONDS', 0.2)
        # As on macOS, without pidfds.
        monkeypatch.setattr(instance, '_pidfd_open', None)

        if stopped:
            # The orphan is gone; what has its ID is not this command's.
            assert instance.stop_orphans(tmp_path, timeout=0.3) == [process.pid]
        else:
            with pytest.raises(instance.InstanceError, match='did not stop'):
                instance.stop_orphans(tmp_path, timeout=0.3)
            assert instance.read_record(tmp_path) is not None

        assert sent == [signal.SIGTERM]
        assert process.poll() is None, 'a process nobody recorded was killed'
    finally:
        process.kill()
        process.wait()


# With a pidfd, every signal goes to the verified process, even if its start
# time can no longer be read. A stand-in is used, to run anywhere.
@pytest.mark.parametrize(
    'readable_later',
    [True, False],
    ids=['', 'the start time cannot be read later'],
)
def test_stop_orphans_signals_through_the_handle_it_looked_at(
    tmp_path: pathlib.Path,
    monkeypatch: pytest.MonkeyPatch,
    readable_later: bool,
) -> None:
    finished = subprocess.Popen([sys.executable, '-c', 'pass'])
    finished.wait()
    process = _ignoring_requests_to_stop()
    try:
        instance.write_instance(
            tmp_path,
            _record(
                tmp_path,
                finished.pid,
                started='Mon Jan  1 00:00:00 2001',
                servers=[
                    {
                        'pid': process.pid,
                        'started': instance.process_start_time(process.pid),
                    }
                ],
            ),
        )
        events: List[str] = []
        handles: Dict[int, int] = {}
        kill = os.kill

        def open_handle(pid: int) -> int:
            assert pid == process.pid
            events.append('handle opened')
            handle = os.open(os.devnull, os.O_RDONLY)
            handles[handle] = pid
            return handle

        def send_through(handle: int, signum: int) -> None:
            events.append(signal.Signals(signum).name)
            kill(handles[handle], signum)

        def kill_and_note(pid: int, signum: int) -> None:
            if signum:
                events.append('a signal to an ID')
            kill(pid, signum)

        start_time = instance.process_start_time

        def read_start_time(pid: int) -> str:
            if pid == process.pid:
                if 'SIGTERM' in events and not readable_later:
                    return ''
                events.append('start time read')
            return start_time(pid)

        # raising=False, so that this also runs against older versions.
        monkeypatch.setattr(instance, '_pidfd_open', open_handle, raising=False)
        monkeypatch.setattr(
            instance, '_pidfd_send_signal', send_through, raising=False
        )
        monkeypatch.setattr(os, 'kill', kill_and_note)
        monkeypatch.setattr(instance, 'process_start_time', read_start_time)

        assert instance.stop_orphans(tmp_path, timeout=0.3) == [process.pid]

        # The handle first, then the look, then the signals, all through it.
        assert events[:2] == ['handle opened', 'start time read']
        assert [event for event in events if event != 'start time read'] == [
            'handle opened',
            'SIGTERM',
            'SIGKILL',
        ]
        assert process.wait(timeout=10) == -signal.SIGKILL
        # And the handle is given back.
        (handle,) = handles
        with pytest.raises(OSError):
            os.fstat(handle)
    finally:
        process.kill()
        process.wait()


# Fall back to the ID only where pidfds are unsupported. Other errors, such as
# too many open files, refuse the start.
@pytest.mark.parametrize(
    'failure, outcome',
    [
        (errno.EMFILE, 'refused'),
        (errno.ENOSYS, 'stopped by its ID'),
        (errno.EPERM, 'stopped by its ID'),
        (errno.ESRCH, 'gone'),
    ],
    ids=['EMFILE', 'ENOSYS', 'EPERM', 'ESRCH'],
)
def test_stop_orphans_goes_by_why_it_got_no_handle_on_a_process(
    tmp_path: pathlib.Path,
    monkeypatch: pytest.MonkeyPatch,
    failure: int,
    outcome: str,
) -> None:
    finished = subprocess.Popen([sys.executable, '-c', 'pass'])
    finished.wait()
    process = _sleeper()
    try:
        instance.write_instance(
            tmp_path,
            _record(
                tmp_path,
                finished.pid,
                started='Mon Jan  1 00:00:00 2001',
                servers=[
                    {
                        'pid': process.pid,
                        'started': instance.process_start_time(process.pid),
                    }
                ],
            ),
        )
        sent = []
        kill = os.kill

        def kill_and_note(pid: int, signum: int) -> None:
            if pid == process.pid and signum:
                sent.append(signum)
            kill(pid, signum)

        def no_handle(pid: int) -> int:
            raise OSError(failure, os.strerror(failure))

        monkeypatch.setattr(os, 'kill', kill_and_note)
        monkeypatch.setattr(instance, '_pidfd_open', no_handle)
        monkeypatch.setattr(
            instance, '_pidfd_send_signal', lambda handle, signum: None
        )

        if outcome == 'refused':
            with pytest.raises(instance.InstanceError) as refused:
                instance.stop_orphans(tmp_path)
            assert f'process {process.pid}' in str(refused.value)
            assert os.strerror(failure) in str(refused.value)
            assert instance.read_record(tmp_path) is not None
        elif outcome == 'gone':
            assert instance.stop_orphans(tmp_path) == []
        else:
            assert instance.stop_orphans(tmp_path) == [process.pid]

        if outcome == 'stopped by its ID':
            assert sent == [signal.SIGTERM]
            assert process.wait(timeout=10) == -signal.SIGTERM
        else:
            assert sent == []
            assert process.poll() is None
    finally:
        process.kill()
        process.wait()


# A process that cannot be identified must not be taken for gone, or its record
# would be lost.
@pytest.mark.parametrize(
    'recorded',
    [True, False],
    ids=['its start time cannot be read', 'no start time was recorded'],
)
def test_stop_orphans_refuses_where_it_cannot_tell_whose_a_process_is(
    tmp_path: pathlib.Path, monkeypatch: pytest.MonkeyPatch, recorded: bool
) -> None:
    finished = subprocess.Popen([sys.executable, '-c', 'pass'])
    finished.wait()
    process = _sleeper()
    try:
        started = instance.process_start_time(process.pid)
        assert started
        instance.write_instance(
            tmp_path,
            _record(
                tmp_path,
                finished.pid,
                started='Mon Jan  1 00:00:00 2001',
                servers=[
                    {'pid': process.pid, 'started': started if recorded else ''}
                ],
            ),
        )
        if recorded:
            start_time = instance.process_start_time
            monkeypatch.setattr(
                instance,
                'process_start_time',
                lambda pid: '' if pid == process.pid else start_time(pid),
            )
        before = time.monotonic()

        with pytest.raises(instance.InstanceError) as refused:
            instance.stop_orphans(tmp_path)

        assert f'processes {process.pid}' in str(refused.value)
        assert 'were not stopped' in str(refused.value)
        # Nothing was sent that it would have had to wait for.
        assert time.monotonic() - before < 5
        assert process.poll() is None
        assert instance.read_record(tmp_path) is not None
    finally:
        process.kill()
        process.wait()


def test_stop_orphans_leaves_a_running_installation_alone(
    tmp_path: pathlib.Path,
) -> None:
    server = _sleeper()
    try:
        instance.write_instance(
            tmp_path,
            _record(
                tmp_path,
                os.getpid(),
                started=instance.process_start_time(os.getpid()),
                servers=[
                    {
                        'pid': server.pid,
                        'started': instance.process_start_time(server.pid),
                    }
                ],
            ),
        )
        assert instance.stop_orphans(tmp_path) == []
        assert server.poll() is None
    finally:
        server.kill()
        server.wait()


# Holds a worker lock like the API server.
_LOCK_HOLDER = """\
import fcntl, os, sys, time
held = open(sys.argv[1], 'a+')
fcntl.flock(held, fcntl.LOCK_EX | fcntl.LOCK_NB)
held.truncate(0)
held.write(str(os.getpid()) + '\\n' + sys.argv[2] + '\\n')
held.flush()
time.sleep(120)
"""


def _hold(lock: pathlib.Path, launch_id: str) -> subprocess.Popen:
    """Starts a process that holds the lock, and waits until it does."""
    holder = subprocess.Popen(
        [sys.executable, '-c', _LOCK_HOLDER, str(lock), launch_id]
    )
    deadline = time.monotonic() + 30
    while not (lock.exists() and lock.read_text().count('\n') == 2):
        assert holder.poll() is None, 'the lock could not be taken'
        assert time.monotonic() < deadline
        time.sleep(0.05)
    return holder


# The lock is beside the linked database, not beside the link.
def test_the_server_over_a_linked_database_is_found_by_its_lock(
    tmp_path: pathlib.Path,
) -> None:
    data_dir = instance.resolve_data_dir(str(tmp_path / 'data'))
    data_dir.mkdir()
    elsewhere = data_dir.parent / 'elsewhere'
    elsewhere.mkdir()
    database = elsewhere / 'real.sqlite'
    database.write_text('')
    (data_dir / instance.DATABASE).symlink_to(database)
    # Where the server puts it.
    lock = elsewhere / 'real.sqlite.worker.lock'
    server = _hold(lock, 'the-launch')
    try:
        # Not a server of the launch on record: it is named, and left alone.
        with pytest.raises(instance.InstanceError) as refused:
            instance.stop_unrecorded_server(data_dir, 'another-launch')
        assert f'by process {server.pid}' in str(refused.value)
        assert str(lock) in str(refused.value)
        assert server.poll() is None

        # The server of the launch on record is stopped.
        assert (
            instance.stop_unrecorded_server(data_dir, 'the-launch')
            == server.pid
        )
        assert server.wait(timeout=10) == -signal.SIGTERM
    finally:
        server.kill()
        server.wait()


# Must match ResolveWorkerLockPath in backend/src/apiserver/kfpruntime/lock.go.
def test_the_worker_lock_is_named_as_the_server_names_it(
    tmp_path: pathlib.Path,
) -> None:
    root = instance.resolve_data_dir(str(tmp_path))
    elsewhere = root / 'elsewhere'
    elsewhere.mkdir()
    (elsewhere / 'real.sqlite').write_text('')

    def lock_of(data_dir: pathlib.Path) -> str:
        worker = os.path.relpath(instance.worker_lock_path(data_dir), root)
        # Must match ResolveDatabaseUsePath.
        assert os.path.relpath(instance.use_lock_path(data_dir), root) == (
            worker.removesuffix('.worker.lock') + '.use.lock'
        )
        return worker

    # Before the database exists, and before its directory does.
    (root / 'new').mkdir()
    assert lock_of(root / 'new') == 'new/metadata.sqlite.worker.lock'
    assert lock_of(root / 'no' / 'such') == (
        'no/such/metadata.sqlite.worker.lock'
    )

    (root / 'plain').mkdir()
    (root / 'plain' / instance.DATABASE).write_text('')
    assert lock_of(root / 'plain') == 'plain/metadata.sqlite.worker.lock'

    # Beside the target, through chained and relative links.
    (root / 'linked').mkdir()
    (root / 'linked' / 'second').symlink_to('../elsewhere/real.sqlite')
    (root / 'linked' / instance.DATABASE).symlink_to(root / 'linked' / 'second')
    assert lock_of(root / 'linked') == 'elsewhere/real.sqlite.worker.lock'

    # Through a link to the directory, as the server is given the name.
    (root / 'alias').symlink_to(root / 'plain')
    assert lock_of(root / 'alias') == 'plain/metadata.sqlite.worker.lock'

    # Links to a missing database are followed too, so the lock does not move
    # once it is created.
    def dangling(name: str, target: Any) -> pathlib.Path:
        (root / name).mkdir()
        (root / name / instance.DATABASE).symlink_to(target)
        return root / name

    (root / 'linked-directory').symlink_to(elsewhere)
    for data_dir, lock in (
        (dangling('absolute', elsewhere / 'absent'), 'elsewhere/absent'),
        (dangling('relative', '../elsewhere/absent'), 'elsewhere/absent'),
        (
            dangling('through', root / 'linked-directory' / 'absent'),
            'elsewhere/absent',
        ),
        (
            dangling('into-nothing', root / 'nowhere' / 'deeper' / 'absent'),
            'nowhere/deeper/absent',
        ),
    ):
        assert lock_of(data_dir) == lock + '.worker.lock'
    # Over two links that end nowhere.
    (root / 'chain').mkdir()
    (root / 'chain' / 'second').symlink_to('../linked-directory/absent')
    (root / 'chain' / instance.DATABASE).symlink_to('second')
    assert lock_of(root / 'chain') == 'elsewhere/absent.worker.lock'

    # ".." is relative to where the preceding link leads, as for the operating
    # system.
    (elsewhere / 'inner').mkdir()
    for name, target in (('to-be-made', 'new'), ('made', 'real.sqlite')):
        data_dir = dangling(name, f'pivot/../{target}')
        (data_dir / 'pivot').symlink_to('../elsewhere/inner')
        assert lock_of(data_dir) == f'elsewhere/{target}.worker.lock'
    assert instance._resolve_name(str(root / 'made' / instance.DATABASE)) == (
        os.path.realpath(root / 'made' / instance.DATABASE)
    )

    # Chains longer than the operating system follows still resolve.
    def chain(name: str, links: int, end: str) -> pathlib.Path:
        (root / name).mkdir()
        for number in range(links):
            link = instance.DATABASE if number == 0 else f'link-{number}'
            target = end if number == links - 1 else f'link-{number + 1}'
            (root / name / link).symlink_to(target)
        return root / name

    for links in (41, 60):
        data_dir = chain(f'chain-of-{links}', links, '../elsewhere/real.sqlite')
        assert lock_of(data_dir) == 'elsewhere/real.sqlite.worker.lock'

    # Link loops, or more than 255 links, give no name and no lock.
    for data_dir in (
        dangling('loop', root / 'loop' / instance.DATABASE),
        chain('loop-of-two', 2, instance.DATABASE),
        chain('chain-of-256', 256, '../elsewhere/real.sqlite'),
    ):
        for lock_path in (instance.worker_lock_path, instance.use_lock_path):
            with pytest.raises(instance.InstanceError) as endless:
                lock_path(data_dir)
            assert str(data_dir / instance.DATABASE) in str(endless.value)
            assert 'do not come to an end' in str(endless.value)


# A part that cannot be read may be a link, so it gives no lock.
@pytest.mark.skipif(os.geteuid() == 0, reason='root may look at anything')
def test_a_database_whose_name_cannot_be_looked_at_has_no_lock(
    tmp_path: pathlib.Path,
) -> None:
    root = instance.resolve_data_dir(str(tmp_path))
    (root / 'closed').mkdir()
    (root / 'closed' / 'real.sqlite').write_text('')
    (root / 'data').mkdir()
    (root / 'data' / instance.DATABASE).symlink_to(
        root / 'closed' / 'real.sqlite'
    )
    os.chmod(root / 'closed', 0)
    try:
        with pytest.raises(instance.InstanceError) as closed:
            instance.worker_lock_path(root / 'data')
    finally:
        os.chmod(root / 'closed', 0o700)
    assert str(root / 'closed' / 'real.sqlite') in str(closed.value)
    assert 'cannot be looked at' in str(closed.value)


# Relative paths are resolved from the working directory, part by part.
def test_a_name_is_walked_as_the_operating_system_walks_it(
    tmp_path: pathlib.Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    root = instance.resolve_data_dir(str(tmp_path))
    (root / 'elsewhere' / 'inner').mkdir(parents=True)
    (root / 'elsewhere' / 'real.sqlite').write_text('')
    (root / 'data').mkdir()
    (root / 'data' / 'pivot').symlink_to('../elsewhere/inner')
    (root / 'data' / 'made').symlink_to('pivot/../real.sqlite')
    (root / 'data' / 'to-be-made').symlink_to('pivot/../new.sqlite')
    (root / 'data' / 'loop').symlink_to('loop')
    monkeypatch.chdir(root)

    for name, walked in (
        ('data/made', 'elsewhere/real.sqlite'),
        ('./data/./made', 'elsewhere/real.sqlite'),
        ('data/to-be-made', 'elsewhere/new.sqlite'),
        ('data/pivot/../../data/to-be-made', 'elsewhere/new.sqlite'),
        ('elsewhere/../data/to-be-made', 'elsewhere/new.sqlite'),
        ('nothing/../here', 'here'),
        (f'../{root.name}/data/made', 'elsewhere/real.sqlite'),
        (f'{root}//data/./made', 'elsewhere/real.sqlite'),
    ):
        assert instance._resolve_name(name) == str(root / walked), name
        if os.path.exists(name):
            assert instance._resolve_name(name) == os.path.realpath(name), name
    # A link that leads back to itself has no name.
    with pytest.raises(instance.InstanceError, match='do not come to an end'):
        instance._resolve_name('data/./loop')
    # ".." after a link in the name itself is resolved the same way.
    assert instance._resolve_name('data/pivot/../new.sqlite') == str(
        root / 'elsewhere' / 'new.sqlite'
    )
    assert instance._resolve_name(
        'data/pivot/../real.sqlite'
    ) == os.path.realpath('data/pivot/../real.sqlite')


def _installation(tmp_path: pathlib.Path) -> pathlib.Path:
    """A data directory as a stopped installation leaves it."""
    data_dir = instance.resolve_data_dir(str(tmp_path / 'data'))
    (data_dir / instance.ARTIFACTS / 'run').mkdir(parents=True)
    (data_dir / instance.ARTIFACTS / 'run' / 'model').write_text('weights')
    (data_dir / instance.LOGS).mkdir()
    (data_dir / instance.DATABASE).write_text('')
    # What its launcher left there: its mark, and what it held while it ran.
    (data_dir / instance.MARKER_FILE).write_text(instance.MARKER_TEXT)
    (data_dir / instance.LOCK_FILE).touch()
    return data_dir


# Only a launcher's mark identifies an installation. A file named "lock" does
# not.
def test_a_directory_that_kfp_local_did_not_set_up_is_not_deleted_from(
    tmp_path: pathlib.Path,
) -> None:
    directory = instance.resolve_data_dir(str(tmp_path / 'theirs'))
    (directory / instance.LOGS).mkdir(parents=True)
    (directory / instance.LOGS / 'other-app.log').write_text('theirs')
    (directory / instance.LOCK_FILE).touch()

    with pytest.raises(
        instance.InstanceError, match='is not the data directory'
    ):
        instance.delete_data(directory)
    assert (directory / instance.LOGS / 'other-app.log').read_text() == 'theirs'

    # Nor is it set up as one.
    with pytest.raises(instance.InstanceError) as refused:
        instance.claim(directory)
    assert 'already holds logs' in str(refused.value)
    assert 'Use an empty directory' in str(refused.value)
    assert not (directory / instance.MARKER_FILE).exists()
    with pytest.raises(
        instance.InstanceError, match='is not the data directory'
    ):
        instance.delete_data(directory)

    # A mark that is something else than the launcher's file is none.
    for make in (
        lambda mark: mark.write_text('mine\n'),
        lambda mark: mark.mkdir(),
        lambda mark: mark.symlink_to(tmp_path / 'elsewhere'),
    ):
        mark = directory / instance.MARKER_FILE
        make(mark)
        assert not instance.is_installation(directory)
        with pytest.raises(
            instance.InstanceError, match='is not the data directory'
        ):
            instance.delete_data(directory)
        if mark.is_dir() and not mark.is_symlink():
            mark.rmdir()
        else:
            mark.unlink()
    assert (directory / instance.LOGS / 'other-app.log').read_text() == 'theirs'


# Setting up a directory must not overwrite existing files, not even its own
# temporary names.
def test_setting_a_directory_up_replaces_nothing_that_is_there(
    tmp_path: pathlib.Path,
) -> None:
    directory = instance.resolve_data_dir(str(tmp_path / 'project'))
    directory.mkdir()
    theirs = directory / (instance.MARKER_FILE + '.tmp')
    theirs.write_text('theirs')

    instance.claim(directory)

    assert theirs.read_text() == 'theirs'
    assert instance.is_installation(directory)
    assert sorted(entry.name for entry in directory.iterdir()) == sorted(
        [instance.MARKER_FILE, instance.MARKER_FILE + '.tmp']
    ), 'what the mark was written through is left behind'

    # A foreign file with the mark's name is kept, and the setup refused.
    other = instance.resolve_data_dir(str(tmp_path / 'other'))
    other.mkdir()
    (other / instance.MARKER_FILE).write_text('theirs')
    with pytest.raises(instance.InstanceError, match='is not the mark'):
        instance.claim(other)
    assert (other / instance.MARKER_FILE).read_text() == 'theirs'
    assert [entry.name for entry in other.iterdir()] == [instance.MARKER_FILE]

    # Existing files that a running installation would overwrite also prevent
    # the setup.
    for name in (
        instance.INSTANCE_FILE,
        instance.DATABASE + '.worker.lock',
        instance.DATABASE + '.use.lock',
    ):
        third = instance.resolve_data_dir(str(tmp_path / f'holds-{name}'))
        third.mkdir()
        (third / name).write_text('theirs')
        with pytest.raises(
            instance.InstanceError, match=f'already holds {name}'
        ):
            instance.claim(third)
        assert (third / name).read_text() == 'theirs'
        assert [entry.name for entry in third.iterdir()] == [name]


def test_a_directory_is_set_up_once_and_only_while_it_holds_nothing_to_delete(
    tmp_path: pathlib.Path,
) -> None:
    # Other things in it are fine: they are never the installation's.
    directory = instance.resolve_data_dir(str(tmp_path / 'project'))
    directory.mkdir()
    (directory / 'train.py').write_text('print("training")')

    assert not instance.is_installation(directory)
    instance.claim(directory)
    assert instance.is_installation(directory)
    assert (
        directory / instance.MARKER_FILE
    ).read_text() == instance.MARKER_TEXT

    # Once marked, the directory is accepted again.
    (directory / instance.ARTIFACTS).mkdir()
    (directory / instance.DATABASE).write_text('')
    instance.claim(directory)
    instance.delete_data(directory)
    assert sorted(entry.name for entry in directory.iterdir()) == sorted(
        [
            instance.MARKER_FILE,
            instance.LOCK_FILE,
            'metadata.sqlite.use.lock',
            'metadata.sqlite.worker.lock',
            'train.py',
        ]
    )
    # The mark and locks remain.
    assert instance.is_installation(directory)

    # Every name that would be deleted prevents the setup, even as a link.
    for name in instance._KEPT_BY_AN_INSTALLATION:
        other = instance.resolve_data_dir(str(tmp_path / f'holds-{name}'))
        other.mkdir()
        (other / name).symlink_to(tmp_path / 'nowhere')
        with pytest.raises(
            instance.InstanceError, match=f'already holds {name}'
        ):
            instance.claim(other)
        assert not (other / instance.MARKER_FILE).exists()


# No launcher or API server may start during a deletion.
def test_the_data_is_held_by_its_deletion_until_it_is_deleted(
    tmp_path: pathlib.Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    data_dir = _installation(tmp_path)
    rmtree = shutil.rmtree
    deleted = []

    def while_deleting(path: pathlib.Path, *args: Any, **kwargs: Any) -> None:
        # What a launcher starting now is told.
        with pytest.raises(instance.InstanceError, match='already running'):
            with instance.exclusive(data_dir):
                pass
        with pytest.raises(instance.InstanceError) as held:
            instance.stop_unrecorded_server(data_dir, '')
        assert f'by process {os.getpid()}' in str(held.value)
        deleted.append(pathlib.Path(path).name)
        rmtree(path, *args, **kwargs)

    monkeypatch.setattr(shutil, 'rmtree', while_deleting)

    instance.delete_data(data_dir)

    assert sorted(deleted) == [instance.ARTIFACTS, instance.LOGS]
    # The locks stay: deleted, they would keep nobody out.
    assert sorted(entry.name for entry in data_dir.iterdir()) == sorted(
        [
            instance.MARKER_FILE,
            instance.LOCK_FILE,
            'metadata.sqlite.use.lock',
            'metadata.sqlite.worker.lock',
        ]
    )
    # And are free again, for an installation that starts from nothing.
    with instance.exclusive(data_dir):
        pass
    assert instance.stop_unrecorded_server(data_dir, '') is None


# Deleting a linked database changes where servers look for its lock, so both
# names are held.
def test_a_linked_database_is_held_under_both_names_while_it_is_deleted(
    tmp_path: pathlib.Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    data_dir = _installation(tmp_path)
    artifact = data_dir / instance.ARTIFACTS / 'run' / 'model'
    database = data_dir / instance.DATABASE
    database.unlink()
    elsewhere = data_dir.parent / 'elsewhere'
    elsewhere.mkdir()
    (elsewhere / 'real.sqlite').write_text('')
    database.symlink_to(elsewhere / 'real.sqlite')
    beside_the_target = elsewhere / 'real.sqlite.worker.lock'
    beside_the_link = data_dir / 'metadata.sqlite.worker.lock'
    assert instance.worker_lock_path(data_dir) == beside_the_target
    unlink = pathlib.Path.unlink
    looked = []

    def unlink_and_look(path: pathlib.Path, *args: Any, **kwargs: Any) -> None:
        unlink(path, *args, **kwargs)
        if path != database:
            return
        # The link is gone, so this is where a new server's lock would be.
        assert instance.worker_lock_path(data_dir) == beside_the_link
        with pytest.raises(instance.InstanceError) as held:
            instance.stop_unrecorded_server(data_dir, '')
        assert f'by process {os.getpid()}' in str(held.value)
        assert str(beside_the_link) in str(held.value)
        # The lock of a server that started before is not let go either.
        with open(beside_the_target) as other:
            with pytest.raises(OSError):
                fcntl.flock(other, fcntl.LOCK_EX | fcntl.LOCK_NB)
        # The link is deleted first, before anything else.
        assert artifact.exists()
        looked.append(path)

    monkeypatch.setattr(pathlib.Path, 'unlink', unlink_and_look)

    instance.delete_data(data_dir)

    assert looked == [database]
    assert sorted(entry.name for entry in data_dir.iterdir()) == sorted(
        [
            instance.MARKER_FILE,
            instance.LOCK_FILE,
            'metadata.sqlite.use.lock',
            'metadata.sqlite.worker.lock',
        ]
    )
    assert (elsewhere / 'real.sqlite').exists()
    # Both are free again.
    for lock in (beside_the_target, beside_the_link):
        with open(lock) as other:
            fcntl.flock(other, fcntl.LOCK_EX | fcntl.LOCK_NB)


# A lock inside a directory that is deleted would be recreated and exclude no
# one, so this is refused.
@pytest.mark.parametrize('directory', ['runtime/database', 'database'])
def test_the_lock_of_a_database_in_the_data_directory_keeps_its_name(
    tmp_path: pathlib.Path, monkeypatch: pytest.MonkeyPatch, directory: str
) -> None:
    data_dir = _installation(tmp_path)
    artifact = data_dir / instance.ARTIFACTS / 'run' / 'model'
    database = data_dir / instance.DATABASE
    database.unlink()
    (data_dir / directory).mkdir(parents=True)
    target = data_dir / directory / 'real.sqlite'
    target.write_text('')
    database.symlink_to(target)
    # As a worker names it that starts while the link is there.
    lock = instance.worker_lock_path(data_dir)
    assert lock == data_dir / directory / 'real.sqlite.worker.lock'

    def a_worker_takes_the_lock() -> bool:
        # As the API server does, which makes the directory and the file.
        lock.parent.mkdir(parents=True, exist_ok=True)
        with open(lock, 'a+') as handle:
            try:
                fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except OSError:
                return False
            return True

    rmtree = shutil.rmtree
    under_way = []

    def delete_and_look(path: pathlib.Path, *args: Any, **kwargs: Any) -> None:
        rmtree(path, *args, **kwargs)
        under_way.append(pathlib.Path(path).name)
        assert not a_worker_takes_the_lock(), (
            'a worker started over data that was being deleted'
        )

    monkeypatch.setattr(shutil, 'rmtree', delete_and_look)

    if directory.startswith(instance.RUNTIME):
        # The lock would go with the directory, so nothing is deleted.
        with pytest.raises(instance.InstanceError) as refused:
            instance.delete_data(data_dir)
        assert str(lock) in str(refused.value)
        assert not under_way
        assert artifact.exists() and database.is_symlink()
    else:
        # This directory is not deleted, so the lock works.
        instance.delete_data(data_dir)
        assert instance.ARTIFACTS in under_way
        assert not artifact.exists() and not database.is_symlink()
    assert target.exists()
    # Free again once the deletion is over, or was refused.
    assert a_worker_takes_the_lock()


# Opens a database like every server: with a shared lock on the file beside it.
_DATABASE_USER = """\
import fcntl, sys, time
held = open(sys.argv[1], 'a+')
fcntl.flock(held, fcntl.LOCK_SH | fcntl.LOCK_NB)
print('open', flush=True)
time.sleep(120)
"""


def _can_open_the_database(use_lock: pathlib.Path) -> bool:
    """Reports whether a starting server could open the database."""
    with open(use_lock, 'a+') as handle:
        try:
            fcntl.flock(handle, fcntl.LOCK_SH | fcntl.LOCK_NB)
        except OSError:
            return False
        return True


# A server with an external worker holds no worker lock, but has the database
# open.
def test_data_is_not_deleted_under_a_server_that_has_the_database_open(
    tmp_path: pathlib.Path,
) -> None:
    data_dir = _installation(tmp_path)
    artifact = data_dir / instance.ARTIFACTS / 'run' / 'model'
    use_lock = data_dir / 'metadata.sqlite.use.lock'
    server = subprocess.Popen(
        [sys.executable, '-c', _DATABASE_USER, str(use_lock)],
        stdout=subprocess.PIPE,
    )
    try:
        assert server.stdout.readline() == b'open\n'

        with pytest.raises(instance.InstanceError) as refused:
            instance.delete_data(data_dir)

        assert 'has the database' in str(refused.value)
        assert str(use_lock) in str(refused.value)
        assert (data_dir / instance.DATABASE).exists() and artifact.exists()
        assert server.poll() is None
    finally:
        server.kill()
        server.wait()

    instance.delete_data(data_dir)
    assert not (data_dir / instance.DATABASE).exists()


# No server may open the database during deletion, under either name.
@pytest.mark.parametrize('linked', [False, True], ids=['a file', 'a link'])
def test_the_database_cannot_be_opened_while_the_data_is_deleted(
    tmp_path: pathlib.Path, monkeypatch: pytest.MonkeyPatch, linked: bool
) -> None:
    data_dir = _installation(tmp_path)
    use_locks = [data_dir / 'metadata.sqlite.use.lock']
    if linked:
        database = data_dir / instance.DATABASE
        database.unlink()
        elsewhere = data_dir.parent / 'elsewhere'
        elsewhere.mkdir()
        (elsewhere / 'real.sqlite').write_text('')
        database.symlink_to(elsewhere / 'real.sqlite')
        use_locks.append(elsewhere / 'real.sqlite.use.lock')
    rmtree = shutil.rmtree
    under_way = []

    def look_and_delete(path: pathlib.Path, *args: Any, **kwargs: Any) -> None:
        under_way.append(pathlib.Path(path).name)
        for use_lock in use_locks:
            assert not _can_open_the_database(use_lock), (
                f'a server opened the database by {use_lock} while the '
                'data was being deleted'
            )
        rmtree(path, *args, **kwargs)

    monkeypatch.setattr(shutil, 'rmtree', look_and_delete)

    instance.delete_data(data_dir)

    assert instance.ARTIFACTS in under_way
    # The locks stay, and are free again.
    assert sorted(entry.name for entry in data_dir.iterdir()) == sorted(
        [
            instance.MARKER_FILE,
            instance.LOCK_FILE,
            'metadata.sqlite.use.lock',
            'metadata.sqlite.worker.lock',
        ]
    )
    assert all(_can_open_the_database(use_lock) for use_lock in use_locks)


# The locks of a missing linked database are created where it will be.
def test_the_locks_of_a_database_still_to_be_made_are_held_where_it_will_be(
    tmp_path: pathlib.Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    data_dir = _installation(tmp_path)
    database = data_dir / instance.DATABASE
    database.unlink()
    target = data_dir.parent / 'nowhere' / 'deeper' / 'absent.sqlite'
    database.symlink_to(target)
    worker_locks = [
        target.with_name('absent.sqlite.worker.lock'),
        data_dir / 'metadata.sqlite.worker.lock',
    ]
    use_locks = [
        target.with_name('absent.sqlite.use.lock'),
        data_dir / 'metadata.sqlite.use.lock',
    ]
    assert instance.worker_lock_path(data_dir) == worker_locks[0]
    assert instance.use_lock_path(data_dir) == use_locks[0]

    def a_worker_can_start(lock: pathlib.Path) -> bool:
        with open(lock, 'a+') as handle:
            try:
                fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except OSError:
                return False
            return True

    rmtree = shutil.rmtree
    under_way = []

    def look_and_delete(path: pathlib.Path, *args: Any, **kwargs: Any) -> None:
        under_way.append(pathlib.Path(path).name)
        assert not any(a_worker_can_start(lock) for lock in worker_locks)
        assert not any(_can_open_the_database(lock) for lock in use_locks)
        rmtree(path, *args, **kwargs)

    monkeypatch.setattr(shutil, 'rmtree', look_and_delete)

    instance.delete_data(data_dir)

    assert instance.ARTIFACTS in under_way
    assert not database.is_symlink() and not target.exists()
    assert all(a_worker_can_start(lock) for lock in worker_locks)
    assert all(_can_open_the_database(lock) for lock in use_locks)


def _database(path: pathlib.Path, attempts: Optional[int]) -> None:
    """Makes a database as the API server keeps it, with a row for each task
    attempt in flight, or without the table when attempts is None."""
    connection = sqlite3.connect(path)
    try:
        connection.execute('PRAGMA journal_mode=WAL')
        connection.execute('CREATE TABLE runs (UUID TEXT)')
        if attempts is not None:
            connection.execute('CREATE TABLE runtime_tasks (UUID TEXT)')
            connection.executemany(
                'INSERT INTO runtime_tasks VALUES (?)',
                [(f'attempt-{number}',) for number in range(attempts)],
            )
        connection.commit()
    finally:
        connection.close()


def _beside(database: pathlib.Path) -> List[str]:
    """Returns the database and SQLite's files beside it, without the locks."""
    return sorted(
        entry.name
        for entry in database.parent.iterdir()
        if entry.name.startswith(database.name)
        and not entry.name.endswith('.lock')
    )


# A server started by hand may stage elsewhere, but its attempts are in the
# database.
def test_data_is_not_deleted_while_the_database_has_tasks_in_flight(
    tmp_path: pathlib.Path,
) -> None:
    data_dir = _installation(tmp_path)
    artifact = data_dir / instance.ARTIFACTS / 'run' / 'model'
    database = data_dir / instance.DATABASE
    database.unlink()
    _database(database, attempts=2)
    (data_dir / instance.STAGING).mkdir(parents=True)
    before = _beside(database)

    with pytest.raises(instance.InstanceError) as refused:
        instance.delete_data(data_dir)

    assert '2 task attempts' in str(refused.value)
    assert 'kfp local gc' in str(refused.value)
    # Only that server, started the same way, finds its tasks again.
    assert 'Runtime.StagingRoot' in str(refused.value)
    assert 'with the same staging root' in str(refused.value)
    assert database.exists() and artifact.exists()
    # Looking has left nothing beside the database.
    assert _beside(database) == before

    # Released, the rows are gone, and so is what kept the data.
    connection = sqlite3.connect(database)
    connection.execute('DELETE FROM runtime_tasks')
    connection.commit()
    connection.close()
    instance.delete_data(data_dir)
    assert not database.exists() and not artifact.exists()
    assert _beside(database) == []


# Rows still in a killed server's write-ahead log count.
def test_tasks_in_flight_are_seen_in_what_a_killed_server_left(
    tmp_path: pathlib.Path,
) -> None:
    data_dir = _installation(tmp_path)
    database = data_dir / instance.DATABASE
    database.unlink()
    elsewhere = tmp_path / 'live'
    elsewhere.mkdir()
    live = sqlite3.connect(elsewhere / instance.DATABASE)
    try:
        live.execute('PRAGMA journal_mode=WAL')
        live.execute('PRAGMA wal_autocheckpoint=0')
        live.execute('CREATE TABLE runs (UUID TEXT)')
        live.commit()
        live.execute('CREATE TABLE runtime_tasks (UUID TEXT)')
        live.execute("INSERT INTO runtime_tasks VALUES ('attempt')")
        live.commit()
        # As the files are when the server ends without closing them.
        for suffix in ('', '-wal'):
            shutil.copy(
                elsewhere / (instance.DATABASE + suffix),
                data_dir / (instance.DATABASE + suffix),
            )
    finally:
        live.close()
    before = _beside(database)
    assert before == ['metadata.sqlite', 'metadata.sqlite-wal']

    with pytest.raises(instance.InstanceError, match='1 task attempt'):
        instance.delete_data(data_dir)

    assert _beside(database) == before


# Path.exists reports False for chains the OS does not follow, although the
# database exists.
def test_tasks_in_flight_are_seen_through_more_links_than_a_system_follows(
    tmp_path: pathlib.Path,
) -> None:
    data_dir = _installation(tmp_path)
    artifact = data_dir / instance.ARTIFACTS / 'run' / 'model'
    database = data_dir / instance.DATABASE
    database.unlink()
    elsewhere = data_dir.parent / 'elsewhere'
    elsewhere.mkdir()
    _database(elsewhere / 'real.sqlite', attempts=1)
    for number in range(41):
        link = database if number == 0 else data_dir / f'link-{number}'
        link.symlink_to(
            elsewhere / 'real.sqlite' if number == 40 else f'link-{number + 1}'
        )
    assert not database.exists()

    with pytest.raises(instance.InstanceError, match='1 task attempt'):
        instance.delete_data(data_dir)

    assert artifact.exists() and database.is_symlink()


# Only a missing database has no tasks; an unreadable one may.
def test_a_database_that_cannot_be_looked_at_is_not_taken_for_none(
    tmp_path: pathlib.Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    data_dir = _installation(tmp_path)
    database = data_dir / instance.DATABASE
    stat = os.stat

    def stat_but_for_the_database(path: Any, *args: Any, **kwargs: Any) -> Any:
        if os.fspath(path) == str(database):
            raise PermissionError(errno.EACCES, os.strerror(errno.EACCES))
        return stat(path, *args, **kwargs)

    monkeypatch.setattr(os, 'stat', stat_but_for_the_database)

    with pytest.raises(instance.InstanceError) as refused:
        instance._attempts_in_flight(data_dir)
    assert 'could not be looked at' in str(refused.value)
    assert os.strerror(errno.EACCES) in str(refused.value)

    # Missing, directly or behind a link.
    monkeypatch.undo()
    database.unlink()
    assert instance._attempts_in_flight(data_dir) == 0
    database.symlink_to(data_dir.parent / 'to-be-made.sqlite')
    assert instance._attempts_in_flight(data_dir) == 0


@pytest.mark.parametrize(
    'content, deleted',
    [
        (None, True),
        (0, True),
        (b'', True),
        (b'not a database, whatever it is named' * 64, False),
    ],
    ids=[
        'no table of tasks',
        'no task in flight',
        'an empty file',
        'a file that is no database',
    ],
)
def test_a_database_without_tasks_in_flight_is_deleted_and_no_other(
    tmp_path: pathlib.Path, content: Any, deleted: bool
) -> None:
    data_dir = _installation(tmp_path)
    database = data_dir / instance.DATABASE
    database.unlink()
    if isinstance(content, bytes):
        database.write_bytes(content)
    else:
        _database(database, attempts=content)

    if deleted:
        instance.delete_data(data_dir)
        assert not database.exists()
    else:
        # What cannot be read does not say that nothing is in flight.
        with pytest.raises(instance.InstanceError, match='could not be read'):
            instance.delete_data(data_dir)
        assert database.exists()
        assert (data_dir / instance.ARTIFACTS / 'run' / 'model').exists()


# Files SQLite creates beside a linked database are removed.
def test_looking_for_tasks_in_flight_leaves_nothing_beside_a_linked_database(
    tmp_path: pathlib.Path,
) -> None:
    data_dir = _installation(tmp_path)
    database = data_dir / instance.DATABASE
    database.unlink()
    elsewhere = data_dir.parent / 'elsewhere'
    elsewhere.mkdir()
    _database(elsewhere / 'real.sqlite', attempts=0)
    database.symlink_to(elsewhere / 'real.sqlite')

    instance.delete_data(data_dir)

    assert not database.is_symlink()
    assert sorted(entry.name for entry in elsewhere.iterdir()) == [
        'real.sqlite',
        'real.sqlite.use.lock',
        'real.sqlite.worker.lock',
    ]


# A broken link beside the database existed before, and must be kept.
@pytest.mark.parametrize('write_ahead_log', [False, True])
def test_a_link_beside_the_database_that_was_there_before_the_look_stays(
    tmp_path: pathlib.Path, write_ahead_log: bool
) -> None:
    data_dir = _installation(tmp_path)
    database = data_dir / instance.DATABASE
    database.unlink()
    elsewhere = data_dir.parent / 'elsewhere'
    elsewhere.mkdir()
    if write_ahead_log:
        _database(elsewhere / 'real.sqlite', attempts=0)
    else:
        connection = sqlite3.connect(elsewhere / 'real.sqlite')
        connection.execute('CREATE TABLE runtime_tasks (UUID TEXT)')
        connection.commit()
        connection.close()
    database.symlink_to(elsewhere / 'real.sqlite')
    theirs = elsewhere / 'real.sqlite-shm'
    theirs.symlink_to(elsewhere / 'nothing-there')

    try:
        assert instance._attempts_in_flight(data_dir) == 0
    except instance.InstanceError as refused:
        # Some SQLite versions cannot read a write-ahead log with a link in its
        # place.
        assert write_ahead_log and 'could not be read' in str(refused)

    assert theirs.is_symlink()
    assert os.readlink(theirs) == str(elsewhere / 'nothing-there')
    # What the look did make is gone all the same.
    assert not (elsewhere / 'real.sqlite-wal').exists()


# The database must be locked by its resolved name, or the deletion could miss a
# server. A link loop is refused.
def test_data_is_not_deleted_by_a_name_the_database_is_not_locked_by(
    tmp_path: pathlib.Path,
) -> None:
    data_dir = _installation(tmp_path)
    artifact = data_dir / instance.ARTIFACTS / 'run' / 'model'
    database = data_dir / instance.DATABASE
    database.unlink()
    elsewhere = data_dir.parent / 'elsewhere'
    elsewhere.mkdir()
    (elsewhere / 'real.sqlite').write_text('')
    # Through 41 links, which is more than a system follows to open a file.
    for number in range(41):
        link = database if number == 0 else data_dir / f'link-{number}'
        link.symlink_to(
            elsewhere / 'real.sqlite' if number == 40 else f'link-{number + 1}'
        )
    use_lock = elsewhere / 'real.sqlite.use.lock'
    server = subprocess.Popen(
        [sys.executable, '-c', _DATABASE_USER, str(use_lock)],
        stdout=subprocess.PIPE,
    )
    try:
        assert server.stdout.readline() == b'open\n'
        with pytest.raises(instance.InstanceError) as refused:
            instance.delete_data(data_dir)
        assert str(use_lock) in str(refused.value)
        assert artifact.exists() and database.is_symlink()
    finally:
        server.kill()
        server.wait()

    # Links that lead back to themselves.
    (data_dir / 'link-40').unlink()
    (data_dir / 'link-40').symlink_to(database)
    with pytest.raises(instance.InstanceError) as endless:
        instance.delete_data(data_dir)
    assert 'do not come to an end' in str(endless.value)
    assert artifact.exists() and database.is_symlink()


def test_data_is_not_deleted_while_something_may_use_it(
    tmp_path: pathlib.Path,
) -> None:
    data_dir = _installation(tmp_path)
    database = data_dir / instance.DATABASE

    # The killed launcher's servers may still run, and its record is needed.
    finished = subprocess.Popen([sys.executable, '-c', 'pass'])
    finished.wait()
    instance.write_instance(
        data_dir,
        _record(data_dir, finished.pid, started='Mon Jan  1 00:00:00 2001'),
    )
    with pytest.raises(instance.InstanceError, match='without stopping'):
        instance.delete_data(data_dir)
    assert database.exists()
    instance.remove_instance(data_dir)

    # A task that was running when the server was stopped.
    attempt = data_dir / instance.STAGING / 'attempt-of-a-running-task'
    attempt.mkdir(parents=True)
    with pytest.raises(instance.InstanceError) as unreleased:
        instance.delete_data(data_dir)
    assert 'have not been released' in str(unreleased.value)
    assert 'attempt-of-a-running-task' in str(unreleased.value)
    assert database.exists()
    attempt.rmdir()

    # A server over a database that a link leads to, by its lock there.
    database.unlink()
    elsewhere = data_dir.parent / 'elsewhere'
    elsewhere.mkdir()
    (elsewhere / 'real.sqlite').write_text('')
    database.symlink_to(elsewhere / 'real.sqlite')
    server = _hold(elsewhere / 'real.sqlite.worker.lock', '')
    try:
        with pytest.raises(instance.InstanceError) as executing:
            instance.delete_data(data_dir)
        assert f'by process {server.pid}' in str(executing.value)
        assert (data_dir / instance.ARTIFACTS / 'run' / 'model').exists()
    finally:
        server.kill()
        server.wait()

    instance.delete_data(data_dir)
    assert sorted(entry.name for entry in data_dir.iterdir()) == sorted(
        [
            instance.MARKER_FILE,
            instance.LOCK_FILE,
            'metadata.sqlite.use.lock',
            'metadata.sqlite.worker.lock',
        ]
    )
    # The link is deleted, not what it led to.
    assert (elsewhere / 'real.sqlite').exists()

    # Nothing to delete is not an error, and makes no directory.
    instance.delete_data(data_dir.parent / 'absent')
    assert not (data_dir.parent / 'absent').exists()


def test_unreadable_instance_file_is_ignored(tmp_path: pathlib.Path) -> None:
    (tmp_path / instance.INSTANCE_FILE).write_text('{"pid": ')
    assert instance.read_instance(tmp_path) is None
    (tmp_path / instance.INSTANCE_FILE).write_text('{"unexpected": 1}')
    assert instance.read_instance(tmp_path) is None


def _listener() -> socket.socket:
    listener = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    listener.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    listener.bind(('127.0.0.1', 0))
    listener.listen()
    return listener


def test_a_listening_port_is_not_free() -> None:
    with _listener() as listener:
        port = listener.getsockname()[1]
        assert not instance.port_is_free(port)
        # The preferred port is taken, so another one is chosen.
        assert instance.free_port(port) != port
    assert instance.port_is_free(port)
    assert instance.free_port(port) == port


def test_a_port_is_free_right_after_its_server_stopped() -> None:
    # Lingering connections must not make a port look taken.
    listener = _listener()
    port = listener.getsockname()[1]
    client = socket.create_connection(('127.0.0.1', port))
    served, _ = listener.accept()
    # The server closes first, as it does when it is stopped.
    served.close()
    listener.close()
    try:
        assert instance.port_is_free(port)
        assert instance.free_port(port) == port
    finally:
        client.close()
