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
"""Runs the command as a user would, against a stand-in payload."""

import os
import pathlib
import signal
import socket
import subprocess
import sys
import time
import urllib.request
from typing import Dict, List, Optional

import pytest
from kfp_local import instance
from kfp_local import payload as payload_lib

_STARTED = 'Press Ctrl+C to stop.'


def _free_port() -> int:
    with socket.socket() as probe:
        probe.bind(('127.0.0.1', 0))
        return probe.getsockname()[1]


class Launcher:
    """A ``kfp-local`` command running in the background."""

    def __init__(
        self, tmp_path: pathlib.Path, payload: pathlib.Path, tools: pathlib.Path
    ):
        self.data_dir = tmp_path / 'data'
        self.output = tmp_path / 'launcher.out'
        self.environment = dict(os.environ)
        self.environment.update(
            {
                payload_lib.PAYLOAD_ENV: str(payload),
                # Only the stand-in docker and node are found.
                'PATH': f'{tools}{os.pathsep}/usr/bin{os.pathsep}/bin',
            }
        )
        self.process: Optional[subprocess.Popen] = None

    def command(self, *arguments: str) -> List[str]:
        return [
            sys.executable,
            '-m',
            'kfp_local',
            *arguments,
            '--data-dir',
            str(self.data_dir),
        ]

    def run(
        self, *arguments: str, environment: Optional[Dict[str, str]] = None
    ) -> subprocess.CompletedProcess:
        """Runs a command to completion."""
        return subprocess.run(
            self.command(*arguments),
            env={**self.environment, **(environment or {})},
            capture_output=True,
            text=True,
            timeout=60,
            check=False,
        )

    def start(self, *arguments: str) -> None:
        """Starts a serving command and waits until it reports readiness."""
        with open(self.output, 'w') as output:
            self.process = subprocess.Popen(
                self.command(*arguments),
                env=self.environment,
                stdout=output,
                stderr=subprocess.STDOUT,
            )
        deadline = time.monotonic() + 60
        while _STARTED not in self.text():
            assert self.process.poll() is None, self.text()
            assert time.monotonic() < deadline, self.text()
            time.sleep(0.05)

    def text(self) -> str:
        return self.output.read_text() if self.output.exists() else ''

    def interrupt(self) -> int:
        """Presses Ctrl+C and returns the exit code."""
        self.process.send_signal(signal.SIGINT)
        return self.process.wait(timeout=30)


@pytest.fixture
def launcher(tmp_path, fake_payload, fake_tools):
    launcher = Launcher(tmp_path, fake_payload, fake_tools)
    yield launcher
    if launcher.process is not None and launcher.process.poll() is None:
        launcher.process.kill()
        launcher.process.wait()


def _get(url: str) -> str:
    with urllib.request.urlopen(url, timeout=5) as response:
        return response.read().decode()


def _exports(output: str) -> Dict[str, str]:
    return dict(
        line.removeprefix('export ').split('=', 1)
        for line in output.splitlines()
    )


def test_ui_serves_until_interrupted(launcher):
    api_port, rpc_port, ui_port = _free_port(), _free_port(), _free_port()
    launcher.start(
        'ui',
        '--no-browser',
        '--api-port',
        str(api_port),
        '--rpc-port',
        str(rpc_port),
        '--ui-port',
        str(ui_port),
    )

    assert f'KFP UI:  http://127.0.0.1:{ui_port}' in launcher.text()
    assert f'KFP API: http://127.0.0.1:{api_port}' in launcher.text()

    # The UI server is told where artifacts are, and to listen on loopback.
    assert _get(f'http://127.0.0.1:{ui_port}/') == str(
        launcher.data_dir / instance.ARTIFACTS
    )

    # Another terminal finds the running installation.
    env = launcher.run('env')
    assert env.returncode == 0, env.stderr
    assert _exports(env.stdout) == {
        'KF_PIPELINES_ENDPOINT': f'http://127.0.0.1:{api_port}',
        'KF_PIPELINES_UI_ENDPOINT': f'http://127.0.0.1:{ui_port}',
    }

    # A second installation over the same data is refused.
    second = launcher.run('server')
    assert second.returncode == 1
    assert 'already running' in second.stderr

    assert launcher.interrupt() == 0
    assert 'Stopping...' in launcher.text()
    for port in (api_port, ui_port):
        with pytest.raises(OSError):
            _get(f'http://127.0.0.1:{port}/apis/v2/healthz')
    assert not (launcher.data_dir / instance.INSTANCE_FILE).exists()

    # Nothing is running any more, and env says what to do.
    env = launcher.run('env')
    assert env.returncode == 1
    assert env.stdout == ''
    assert 'kfp local ui' in env.stderr

    # It can be started again right away on the same ports.
    launcher.start(
        'ui',
        '--no-browser',
        '--api-port',
        str(api_port),
        '--rpc-port',
        str(rpc_port),
        '--ui-port',
        str(ui_port),
    )
    assert launcher.interrupt() == 0


def test_server_needs_no_node(launcher, tmp_path):
    (tmp_path / 'tools' / 'node').unlink()
    api_port = _free_port()
    launcher.start('server', '--api-port', str(api_port))

    assert 'KFP UI' not in launcher.text()
    assert _exports(launcher.run('env').stdout) == {
        'KF_PIPELINES_ENDPOINT': f'http://127.0.0.1:{api_port}',
    }
    assert launcher.interrupt() == 0


def test_subprocess_executor_needs_no_docker(launcher, tmp_path):
    (tmp_path / 'tools' / 'docker').unlink()
    launcher.start('server', '--executor', 'subprocess')
    log = (launcher.data_dir / instance.LOGS / 'apiserver.log').read_text()
    # Tasks get virtual environments of the Python that runs the command.
    assert f'executor subprocess {sys.executable}' in log
    assert launcher.interrupt() == 0


def test_docker_is_the_default_executor(launcher):
    launcher.start('server')
    log = (launcher.data_dir / instance.LOGS / 'apiserver.log').read_text()
    assert 'executor docker None' in log
    assert launcher.interrupt() == 0

    unknown = launcher.run('server', '--executor', 'kubernetes')
    assert unknown.returncode == 2
    assert "'kubernetes' is not one of 'docker', 'subprocess'" in unknown.stderr


def test_gc_reports_what_the_server_released(launcher):
    stopped = launcher.run('gc')
    assert stopped.returncode == 1
    assert 'Garbage is collected whenever one starts' in stopped.stderr

    launcher.start('server')
    result = launcher.run('gc')
    assert result.returncode == 0, result.stderr
    assert 'Released 3 task attempts of 2 finished runs.' in result.stdout
    assert 'run-1' in result.stdout and 'run-2' in result.stdout
    assert result.stderr == ''
    assert launcher.interrupt() == 0


def test_gc_fails_when_something_is_still_held(launcher):
    launcher.environment['FAKE_GARBAGE'] = 'kept'
    launcher.start('server')
    result = launcher.run('gc')
    assert result.returncode == 1
    assert 'Released 3 task attempts of 2 finished runs.' in result.stdout
    assert '1 runs still hold resources:' in result.stderr
    assert 'run-3: its workload has not stopped yet' in result.stderr
    assert launcher.interrupt() == 0


def test_ui_without_node_starts_nothing(launcher, tmp_path):
    (tmp_path / 'tools' / 'node').unlink()
    result = launcher.run('ui', '--no-browser')
    assert result.returncode == 1
    assert 'needs Node.js' in result.stderr
    assert 'Traceback' not in result.stderr
    assert not (launcher.data_dir / instance.LOGS).exists()


def test_docker_must_be_running(launcher, tmp_path):
    docker = tmp_path / 'tools' / 'docker'
    docker.write_text(
        '#!/bin/sh\necho "Cannot connect to the Docker daemon" >&2\nexit 1\n'
    )
    result = launcher.run('server')
    assert result.returncode == 1
    assert 'Docker daemon is not reachable' in result.stderr
    assert 'Cannot connect to the Docker daemon' in result.stderr

    docker.unlink()
    result = launcher.run('server')
    assert result.returncode == 1
    assert 'docker command was not found' in result.stderr


def test_a_requested_port_that_is_taken_is_an_error(launcher):
    with socket.socket() as taken:
        taken.bind(('127.0.0.1', 0))
        taken.listen()
        port = taken.getsockname()[1]
        result = launcher.run('server', '--api-port', str(port))
    assert result.returncode == 1
    assert f'Port {port} for the API is already in use' in result.stderr


def test_a_server_that_fails_to_start_shows_its_log(launcher):
    result = launcher.run('server', environment={'FAKE_API_SERVER': 'fail'})
    assert result.returncode == 1
    assert 'The API server exited with code 3 while starting' in result.stderr
    assert 'cannot open the database' in result.stderr
    assert 'Traceback' not in result.stderr
    assert not (launcher.data_dir / instance.INSTANCE_FILE).exists()


def test_a_server_that_dies_stops_the_rest(launcher):
    api_port, ui_port = _free_port(), _free_port()
    launcher.start(
        'ui',
        '--no-browser',
        '--api-port',
        str(api_port),
        '--ui-port',
        str(ui_port),
    )

    listening = subprocess.run(
        ['lsof', '-ti', f'tcp:{api_port}', '-sTCP:LISTEN'],
        capture_output=True,
        text=True,
        check=False,
    ).stdout.split()
    if not listening:
        pytest.skip('lsof is needed to find the API server process')
    os.kill(int(listening[0]), signal.SIGKILL)

    assert launcher.process.wait(timeout=30) == 1
    assert 'The API server exited unexpectedly' in launcher.text()
    with pytest.raises(OSError):
        _get(f'http://127.0.0.1:{ui_port}/')
    assert not (launcher.data_dir / instance.INSTANCE_FILE).exists()
