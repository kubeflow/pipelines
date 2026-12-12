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


# /tmp is a link to /private/tmp on macOS, so "--data-dir /tmp/kfp" and
# "--data-dir ." from inside it name one directory in two ways.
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


# The operating system hands a process ID out again. A record names its
# launcher by ID and start time, so that another process which happens to
# have the ID is not taken for it.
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


# A launcher started through a link and killed leaves its registration
# under that name. Started again through the directory itself, the
# installation was registered a second time, and "kfp local env" asked which
# of two installations was meant.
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


# A registration is written in place, so a reader can find it empty for a
# moment. The installation is then looked up again holding the list, and
# found. It was still listed under the name the empty registration gave,
# which is the current directory for every one of them: of two installations
# read that way one was dropped, and "kfp local env" pointed the SDK at the
# other without asking which was meant. From inside the data directory of
# one of them, the empty registration of the other was read as that one.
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


# The registration of a launcher that is gone is removed by whoever reads
# the list. A new launcher over the same data registers under the same name.
# If it does so between the look that found the old one gone and the
# removal, it must not lose its registration: "kfp local env" would no
# longer find it.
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
                    # Its ID was recorded for a server that has ended since:
                    # the start time does not match, and it is left alone.
                    {
                        'pid': bystander.pid,
                        'started': 'Mon Jan  1 00:00:00 2001',
                    },
                ],
            ),
        )

        before = time.monotonic()
        assert instance.stop_orphans(tmp_path) == [orphan.pid]

        # It ended when asked to. This test is its parent and has not
        # collected it yet, which is not a reason to wait out the 15
        # seconds given to a server that ignores the request.
        assert time.monotonic() - before < 10
        assert orphan.wait(timeout=10) == -signal.SIGTERM
        assert bystander.poll() is None
        # The record stays for the caller: it also says which launch a
        # server that was not recorded belongs to.
        assert instance.read_record(tmp_path) is not None
    finally:
        for process in (orphan, bystander):
            process.kill()
            process.wait()


# That a process was sent a kill does not say that it is gone. Until it is,
# it may hold its port, and the record is what the next start finds it by.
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


# A server's process records itself before it is the server, so that a
# launcher that dies right after starting it leaves a server the next start
# can find. Between its start and its record the process is known to nobody,
# and the next launcher must not get to look meanwhile: the process holds
# the data directory itself until it has made its record.
def test_a_server_holds_the_data_directory_until_it_has_recorded_itself(
    tmp_path: pathlib.Path,
) -> None:
    data_dir = instance.resolve_data_dir(str(tmp_path / 'data'))
    data_dir.mkdir()
    record = instance.server_record(data_dir, instance.API_SERVER)
    # Where the launcher has registered the installation by then.
    record.parent.mkdir(parents=True)
    # A ps that waits to be let go: the moment between the start of the
    # process and its record, for as long as the test needs it.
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


# The launcher has always started its servers on a machine without ps, where
# a process cannot be told from another with its ID, and stopped none of them
# for a later launcher. A server that records itself does the same: its
# record is without a start time, and is a record all the same.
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


# ps prints a start time in the time zone, and the language, of whoever asks.
# A server recorded by a launcher in one shell and looked at by the next
# launcher in another, with another TZ, had two start times that did not
# match: it was taken for a process that had ended and left its ID to
# another, left running, and its record removed.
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


# The launcher reads a server's start time once, and records the server
# without one where ps fails it that once. Its entry replaced what the
# server had recorded of itself, start time and all: the server was then not
# one that a later start could tell from another process, it was left
# running, and the record that named it was removed.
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
                    # As the launcher records a server whose start time it
                    # could not read.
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


# What a process is recorded by is its ID and its start time, and stop_orphans
# looked at the start time once. A server that ended while it was waited for
# leaves its ID to be handed out again: the kill that follows a request to
# stop that went unheeded then hit whatever process had the ID by then. And
# where the start time cannot be read, nothing says whose the ID is.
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
    # The orphan until it is asked to stop, and from then on a process that
    # was given the orphan's ID, which has no reason to heed the request.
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
        # Where the system has no handle on a process itself, as on macOS:
        # all there is to send a signal to is the ID.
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


# Looking at whose an ID is and then sending a signal to the ID leaves the
# moment between the two, in which the ID can change hands. A handle on the
# process itself, which Linux has, does not: opened first, and then seen to
# be on the recorded process, it is what every signal goes through, also
# when the start time can no longer be read by the time of the kill. The
# handle here is a stand-in, so that this runs where there is none.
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

        # Set also where the launcher does not have the names, so that this
        # can be run against one that sends its signals to IDs.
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


# Why a handle could not be opened says what to do without one. A system
# that has no such handles, or lets no process ask for one, leaves the ID to
# go by. No process with the ID means that the server is gone. Anything
# else, too many open files say, is a system that has handles and did not
# give one this time: sending the signal to the ID then would bring back the
# moment that the handle is there to close, so the start is refused.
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


# A recorded server whose start time could not be read at the first look was
# taken for gone, and so was one that had been recorded without a start
# time. Nothing was sent to it, the start went on, and the record that named
# it was removed: the server was left with nothing a later start could find
# it by.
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


# Holds a lock the way the API server holds its worker lock: for as long as
# it runs, with its process ID and the ID of the launch it was started for.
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


# The API server follows the links in the name of its database before it
# puts its lock beside it. The launcher looked beside the link, found no
# lock there, and started a second server over the database of a server
# that a killed launcher had left running.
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


# By the rules of ResolveWorkerLockPath in
# backend/src/apiserver/kfpruntime/lock.go.
def test_the_worker_lock_is_named_as_the_server_names_it(
    tmp_path: pathlib.Path,
) -> None:
    root = instance.resolve_data_dir(str(tmp_path))
    elsewhere = root / 'elsewhere'
    elsewhere.mkdir()
    (elsewhere / 'real.sqlite').write_text('')

    def lock_of(data_dir: pathlib.Path) -> str:
        worker = os.path.relpath(instance.worker_lock_path(data_dir), root)
        # The lock on the use of the database has the same name, by
        # ResolveDatabaseUsePath, but for what it ends in.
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

    # Beside what a link leads to, also over a second link and a relative
    # one.
    (root / 'linked').mkdir()
    (root / 'linked' / 'second').symlink_to('../elsewhere/real.sqlite')
    (root / 'linked' / instance.DATABASE).symlink_to(root / 'linked' / 'second')
    assert lock_of(root / 'linked') == 'elsewhere/real.sqlite.worker.lock'

    # Through a link to the directory, as the server is given the name.
    (root / 'alias').symlink_to(root / 'plain')
    assert lock_of(root / 'alias') == 'plain/metadata.sqlite.worker.lock'

    # A link to a database that does not exist yet is followed as well, to
    # where the database will be: the lock is in one place before the
    # database is made and after. The lock used to be beside such a link.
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

    # A ".." in what a link names is taken from where the links before it
    # lead, as the operating system takes it, and not from how the name is
    # written: after a part that is a link to elsewhere/inner it is
    # elsewhere. The lock used to be put beside the link here. With the
    # database there, the name is the one the system has for it.
    (elsewhere / 'inner').mkdir()
    for name, target in (('to-be-made', 'new'), ('made', 'real.sqlite')):
        data_dir = dangling(name, f'pivot/../{target}')
        (data_dir / 'pivot').symlink_to('../elsewhere/inner')
        assert lock_of(data_dir) == f'elsewhere/{target}.worker.lock'
    assert instance._resolve_name(str(root / 'made' / instance.DATABASE)) == (
        os.path.realpath(root / 'made' / instance.DATABASE)
    )

    # More links than an operating system follows when it opens a file are
    # followed too, to where they end: 41 and 60 of them here. The lock was
    # beside the first of 41, and so not where a server put it that was
    # given the database by its own name.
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

    # Links that do not come to an end give the database no name, and so no
    # lock: there is none that a server reaching it another way would
    # share. They used to give the name of the link. More than 255 links
    # are taken for such.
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


# Not being able to look at a part of a name is not the same as nothing
# being there: what is there may be a link. Such a name has no lock either.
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


# The server names its locks from the path it is configured with, which can
# be relative and can have "." and ".." in it. A name is walked from the
# working directory, one part at a time.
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
    # A ".." written in the name itself is walked like one in a link's
    # target: from where the link before it led, as the system takes it.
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


# A file named "lock" was all it took for a directory to count as the data of
# an installation: in a directory "kfp local" had never used, adding one was
# enough for the deletion to remove logs/ with somebody else's files in it.
# What counts is the mark a launcher leaves when it sets a directory up, and
# it only sets up a directory that holds none of the names it would later
# delete.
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

    # Nor is it set up as one: what is there would become the installation's
    # to delete.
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


# Setting a directory up wrote the mark through a file of a fixed name beside
# it, kfp-local.installation.tmp. A file of somebody else's by that name, in
# a directory that was otherwise fine to set up, was truncated and then
# renamed into the mark. Nothing that is there is written to or replaced:
# not by the mark, and not by the record of a running installation.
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

    # Something of somebody else's under the name of the mark itself stays
    # what it is, and the directory is not set up.
    other = instance.resolve_data_dir(str(tmp_path / 'other'))
    other.mkdir()
    (other / instance.MARKER_FILE).write_text('theirs')
    with pytest.raises(instance.InstanceError, match='is not the mark'):
        instance.claim(other)
    assert (other / instance.MARKER_FILE).read_text() == 'theirs'
    assert [entry.name for entry in other.iterdir()] == [instance.MARKER_FILE]

    # Nor is a directory set up that holds a file an installation would
    # overwrite as it runs: the record of its launcher, and the locks its
    # server writes its process into.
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

    # From then on what the installation keeps there is its own, and a
    # later start finds the directory set up.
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
    # The mark stays, as the locks do: the directory is still one that was
    # set up for an installation.
    assert instance.is_installation(directory)

    # Every name that is deleted with the data keeps a directory from
    # being set up, also a link by that name.
    for name in instance._KEPT_BY_AN_INSTALLATION:
        other = instance.resolve_data_dir(str(tmp_path / f'holds-{name}'))
        other.mkdir()
        (other / name).symlink_to(tmp_path / 'nowhere')
        with pytest.raises(
            instance.InstanceError, match=f'already holds {name}'
        ):
            instance.claim(other)
        assert not (other / instance.MARKER_FILE).exists()


# Deleting the data must not be something a start can get in between of: a
# launcher that took the directory after it was found free would have its
# database and artifacts deleted under it, and so would an API server.
def test_the_data_is_held_by_its_deletion_until_it_is_deleted(
    tmp_path: pathlib.Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    data_dir = _installation(tmp_path)
    rmtree = shutil.rmtree
    deleted = []

    def while_deleting(path: pathlib.Path, *args: Any, **kwargs: Any) -> None:
        # What a launcher is told that starts now, and what the next one
        # would be told of an API server that started now.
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


# The lock is beside the database a link leads to for as long as the link is
# there. Deleting the data deletes the link, and from then on a server names
# its lock by the name in the data directory. Only the first was held: a
# server started by hand found the second free, and started while the
# artifacts and logs were still being deleted.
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
        # The link is gone. This is the lock of a server that starts now,
        # and what the next launcher would be told of that server.
        assert instance.worker_lock_path(data_dir) == beside_the_link
        with pytest.raises(instance.InstanceError) as held:
            instance.stop_unrecorded_server(data_dir, '')
        assert f'by process {os.getpid()}' in str(held.value)
        assert str(beside_the_link) in str(held.value)
        # The lock of a server that started before is not let go either.
        with open(beside_the_target) as other:
            with pytest.raises(OSError):
                fcntl.flock(other, fcntl.LOCK_EX | fcntl.LOCK_NB)
        # The link goes first: with the rest there is nothing left to
        # delete under a server that got in before it.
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


# The lock of a database that a link leads to is beside the database. With
# the database in a directory that the installation keeps in the data
# directory, deleting that directory deleted the lock with it, held as it
# was: a worker that had named its lock while the link was there made the
# file anew, took it, and started over data that was still being deleted. A
# held lock that has lost its name keeps nobody out.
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
        # The directory is not the installation's to delete, and the lock
        # in it is held from the first deletion to the last.
        instance.delete_data(data_dir)
        assert instance.ARTIFACTS in under_way
        assert not artifact.exists() and not database.is_symlink()
    assert target.exists()
    # Free again once the deletion is over, or was refused.
    assert a_worker_takes_the_lock()


# Has a database open the way every server does, whether or not it executes
# runs: with a shared lock on the file beside it, for as long as it lives.
_DATABASE_USER = """\
import fcntl, sys, time
held = open(sys.argv[1], 'a+')
fcntl.flock(held, fcntl.LOCK_SH | fcntl.LOCK_NB)
print('open', flush=True)
time.sleep(120)
"""


def _can_open_the_database(use_lock: pathlib.Path) -> bool:
    """Says whether a server that starts now would get to open the database:
    it takes the lock shared, and does not wait for it."""
    with open(use_lock, 'a+') as handle:
        try:
            fcntl.flock(handle, fcntl.LOCK_SH | fcntl.LOCK_NB)
        except OSError:
            return False
        return True


# An API server that leaves its runs to an independent worker executes none,
# and holds no worker lock. It has the database open all the same, and the
# database was deleted under it: nothing that the deletion looked at said
# that the server was there.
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


# And a server that starts while the data is being deleted must not get to
# open the database, under whichever name it knows the file by: beside what a
# link leads to while the link is there, beside the name itself once it is
# gone.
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


# The locks of a database that a link names and that does not exist yet are
# where the database will be, which is where a server that starts looks for
# them, and makes them, and the directory for them. The deletion holds them
# there too, so it makes them the same way.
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
    """Returns the database and the files SQLite has beside it, which the locks
    are not among."""
    return sorted(
        entry.name
        for entry in database.parent.iterdir()
        if entry.name.startswith(database.name)
        and not entry.name.endswith('.lock')
    )


# The staging directory under the data directory is where the launcher has
# its server stage tasks, and where the deletion looked for tasks that may
# still be running. A server that somebody starts by hand over the same
# database can stage elsewhere. Stopped in the middle of a task, it left
# nothing under the data directory, and the database that says how to take
# the task up again was deleted. What says that a task is in flight,
# wherever it is staged, is the database itself.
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
    # Starting the installation again is the way out for what its own
    # server staged. What a server that was started by hand staged
    # somewhere else is only found again by that server, started the same
    # way.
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


# A server that was killed has rows that are not in the database file yet,
# only in the log beside it. They count.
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


# Whether there is a database was asked with Path.exists, which says no for
# whatever keeps it from looking. Through 41 links the system does not get
# to the database, exists said no, and the data was deleted with a task in
# flight that SQLite, given the database's own name, reads without trouble.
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


# Only a database that is not there has no tasks in flight. One that cannot
# be looked at may have.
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

    # Not there, as before a server has made it, or behind a link to where
    # it will be made.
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


# The database of a link is read where the link leads, and SQLite makes its
# own files beside a database it reads. Those are not among what the deletion
# removes there, so the look removes what it made.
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


# What the look made is what was not there before it, and that was asked
# with exists, which follows links: a link beside the database that led
# nowhere passed for nothing there, and was removed afterwards as something
# the look had made.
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
        # A database with a write-ahead log has such a file of its own,
        # and some SQLite does not read it with a link in that place.
        assert write_ahead_log and 'could not be read' in str(refused)

    assert theirs.is_symlink()
    assert os.readlink(theirs) == str(elsewhere / 'nothing-there')
    # What the look did make is gone all the same.
    assert not (elsewhere / 'real.sqlite-wal').exists()


# A database that is reached through more links than the launcher followed
# had its locks named beside the first of them. A server that had the
# database open by its own name held the lock beside the database, which
# the deletion never looked at: the logs, the artifacts and the link were
# deleted under it. And for links that do not end there is no telling which
# database it is at all.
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

    # A launcher that was killed: its servers may still be there, and its
    # record is what the next start finds them by.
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
    # A server that just served a connection leaves it lingering for a while
    # after closing. A probe that does not listen the way the servers do sees
    # the port as taken, and the installation cannot be restarted on the
    # same ports.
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
