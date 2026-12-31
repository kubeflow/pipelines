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

import os
import pathlib
import re
import socket
import sys
from typing import Optional

import pytest
from kfp_local import supervisor


def _server(directory: pathlib.Path, name: str) -> supervisor.Process:
    """A process that answers its readiness URL, as a server does."""
    with socket.socket() as probe:
        probe.bind(('127.0.0.1', 0))
        port = probe.getsockname()[1]
    return supervisor.Process(
        name=name,
        command=[
            sys.executable,
            '-m',
            'http.server',
            str(port),
            '--bind',
            '127.0.0.1',
            '--directory',
            str(directory),
        ],
        environment=dict(os.environ),
        log_path=directory / f'{name}.log',
        ready_url=f'http://127.0.0.1:{port}/',
    )


# The servers are stopped even if "Stopping..." cannot be printed.
def test_the_servers_are_stopped_when_the_stop_cannot_be_announced(
    tmp_path: pathlib.Path,
) -> None:
    processes = supervisor.Supervisor()
    first = _server(tmp_path, 'first')
    second: Optional[supervisor.Process] = None
    try:
        processes.start(first)
        # Pick this port after the first server listens, or both could get the
        # same one.
        second = _server(tmp_path, 'second')
        processes.start(second)
        first.handle.kill()
        first.handle.wait()

        def closed_output() -> None:
            raise BrokenPipeError('the terminal is gone')

        with pytest.raises(BrokenPipeError):
            processes.wait(on_stopping=closed_output)

        assert second.exit_code() is not None, 'a server was left running'
    finally:
        for process in (first, second):
            if process is None:
                continue
            if process.handle is not None and process.handle.poll() is None:
                process.handle.kill()
                process.handle.wait()


def test_only_the_end_of_a_log_is_read_to_show_its_last_lines(
    tmp_path: pathlib.Path,
) -> None:
    log = tmp_path / 'server.log'
    process = supervisor.Process(
        name='server', command=[], environment={}, log_path=log, ready_url=''
    )
    assert process.log_tail() == ''

    log.write_text(''.join(f'line {number}\n' for number in range(100)))
    assert process.log_tail(lines=3) == 'line 97\nline 98\nline 99'

    # Megabytes without a line break cost no more than the end that is shown.
    megabyte = 1024 * 1024
    log.write_text('x' * 5 * megabyte + '\nthe server gave up\n')
    tail = process.log_tail(lines=2)
    assert tail.endswith('x\nthe server gave up')
    assert len(tail) < megabyte


def test_a_server_may_finish_recording_a_result_before_it_is_killed() -> None:
    coordinator = (
        pathlib.Path(__file__).parents[2]
        / 'backend/src/v2/runtime/coordinator/task.go'
    ).read_text()
    match = re.search(
        r'^const recordTimeout = (\d+) \* time\.Second$', coordinator, re.M
    )
    assert match
    assert supervisor.STOP_TIMEOUT_SECONDS > int(match.group(1))
