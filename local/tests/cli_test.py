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

import contextlib
import http.server
import io
import json
import os
import pathlib
import shlex
import shutil
import signal
import socket
import subprocess
import sys
import threading
import time
import urllib.request
from typing import Any, Dict, Iterator, List, Optional, Tuple

import pytest
from kfp.client import local_installation
from kfp_local import instance, runtime
from kfp_local import payload as payload_lib

_STARTED = 'Press Ctrl+C to stop.'


def _free_port() -> int:
    with socket.socket() as probe:
        probe.bind(('127.0.0.1', 0))
        return probe.getsockname()[1]


class Launcher:
    """A ``kfp local`` command running in the background."""

    def __init__(
        self, tmp_path: pathlib.Path, payload: pathlib.Path, tools: pathlib.Path
    ) -> None:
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
        # Servers that a test leaves behind on purpose, for clean_up to end.
        self.started_servers: List[int] = []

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

    def begin(self, *arguments: str) -> None:
        """Starts a serving command without waiting for it."""
        with open(self.output, 'w') as output:
            self.process = subprocess.Popen(
                self.command(*arguments),
                env=self.environment,
                stdout=output,
                stderr=subprocess.STDOUT,
            )

    def servers(self) -> List[int]:
        """Returns the IDs of the server processes started so far."""
        record = instance.read_record(self.data_dir)
        return [] if record is None else [s['pid'] for s in record.servers]

    def text(self) -> str:
        return self.output.read_text() if self.output.exists() else ''

    def interrupt(self) -> int:
        """Presses Ctrl+C and returns the exit code."""
        self.process.send_signal(signal.SIGINT)
        return self.process.wait(timeout=30)

    def clean_up(self) -> None:
        """Ends the command and its servers, however a test left them.

        The servers run in sessions of their own. Ending the command
        without letting it stop them, as a failed test does, leaves them
        running; so does a test that kills the command on purpose.
        """
        servers = self.started_servers + self.servers()
        if self.process is not None and self.process.poll() is None:
            self.process.kill()
            self.process.wait()
        for pid in servers:
            try:
                os.kill(pid, signal.SIGKILL)
            except ProcessLookupError:
                pass


def _exists(pid: int) -> bool:
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    return True


def _gone(pid: int, timeout: float = 10) -> bool:
    """Waits for a process that is not this one's child to end."""
    deadline = time.monotonic() + timeout
    while _exists(pid):
        if time.monotonic() > deadline:
            return False
        time.sleep(0.05)
    return True


def _remove_what_the_servers_recorded(launcher: Launcher) -> None:
    """Leaves the servers of a launcher as those of an older "kfp local", which
    did not record themselves."""
    data_dir = instance.resolve_data_dir(str(launcher.data_dir))
    for server in instance.SERVERS:
        instance.server_record(data_dir, server).unlink(missing_ok=True)


@pytest.fixture
def launcher(
    tmp_path: pathlib.Path, fake_payload: pathlib.Path, fake_tools: pathlib.Path
) -> Iterator[Launcher]:
    launcher = Launcher(tmp_path, fake_payload, fake_tools)
    yield launcher
    launcher.clean_up()


def _get(url: str) -> str:
    with urllib.request.urlopen(url, timeout=5) as response:
        return response.read().decode()


def _exports(output: str) -> Dict[str, str]:
    """Returns where the SDK is pointed after eval "$(kfp local env)".

    The shell pointed at another installation before, as it does when
    the user switches from one to the next.
    """
    shell = subprocess.run(
        ['/bin/sh', '-c', 'eval "$1" && env', 'sh', output],
        env={
            'KF_PIPELINES_ENDPOINT': 'http://127.0.0.1:1',
            'KF_PIPELINES_UI_ENDPOINT': 'http://127.0.0.1:2',
        },
        capture_output=True,
        text=True,
        check=True,
    )
    return dict(
        line.split('=', 1)
        for line in shell.stdout.splitlines()
        if line.startswith('KF_PIPELINES_')
    )


# The UI server asks a cluster for pods and for TensorBoard viewers, and finds
# that cluster in the kubeconfig of the user's shell. An installation without
# a cluster is not to ask the one the user happens to have selected, nor to
# fail over a KUBECONFIG that names no file.
def test_the_ui_server_is_started_without_a_cluster(
    tmp_path: pathlib.Path,
) -> None:
    environment = runtime.ui_environment(tmp_path, 8888)

    assert environment['DISABLE_KUBERNETES'] == 'true'


# The API server runs what it is sent as the local user and has no
# authentication. A browser may call it from the UI's pages, and from no other
# page of this machine: not a notebook server's, nor one of another port that
# somebody got a script into.
def test_the_api_server_is_told_the_ui_as_the_only_page_to_accept() -> None:
    assert (
        runtime.allowed_origins(3000)
        == 'http://127.0.0.1:3000,http://localhost:3000'
    )
    # Without a UI, none.
    assert runtime.allowed_origins(None) == ''


# A browser leaves the port out of the origin it sends for a page of port 80.
# With the port in it, the API server refused the UI's own pages.
def test_the_ui_of_port_80_is_named_as_a_browser_names_it() -> None:
    assert runtime.allowed_origins(80) == 'http://127.0.0.1,http://localhost'


def test_ui_serves_until_interrupted(launcher: Launcher) -> None:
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


# A client that is given host='local' asks the SDK where the installation is,
# and the SDK asks this package for the installations that are running. Both
# are the real ones here; only the servers are stand-ins.
def test_the_sdk_finds_the_running_installation(
    launcher: Launcher, tmp_path: pathlib.Path
) -> None:
    with pytest.raises(
        local_installation.LocalInstallationError, match='kfp local ui'
    ):
        local_installation.endpoints()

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
    # The user is told how, where they started it.
    assert "kfp.Client(host='local')" in launcher.text()

    assert local_installation.endpoints() == (
        f'http://127.0.0.1:{api_port}',
        f'http://127.0.0.1:{ui_port}',
    )

    # With a second installation running, the choice is the caller's.
    other = tmp_path / 'other'
    other.mkdir()
    instance.write_instance(
        other,
        instance.Instance(
            pid=os.getpid(),
            api_endpoint='http://127.0.0.1:1',
            ui_endpoint=None,
            data_dir=str(other),
        ),
    )
    with pytest.raises(local_installation.LocalInstallationError) as refused:
        local_installation.endpoints()
    assert f"host='http://127.0.0.1:{api_port}'" in str(refused.value)
    assert "host='http://127.0.0.1:1'" in str(refused.value)
    assert str(other) in str(refused.value)
    instance.remove_instance(other)

    assert launcher.interrupt() == 0
    with pytest.raises(
        local_installation.LocalInstallationError,
        match='No local installation is running',
    ):
        local_installation.endpoints()


def test_the_sdk_finds_an_installation_without_a_ui(
    launcher: Launcher,
) -> None:
    api_port = _free_port()
    launcher.start('server', '--api-port', str(api_port))

    assert local_installation.endpoints() == (
        f'http://127.0.0.1:{api_port}',
        None,
    )
    assert launcher.interrupt() == 0


def test_server_needs_no_node(
    launcher: Launcher, tmp_path: pathlib.Path
) -> None:
    (tmp_path / 'tools' / 'node').unlink()
    api_port = _free_port()
    launcher.start('server', '--api-port', str(api_port))

    assert 'KFP UI' not in launcher.text()
    assert _exports(launcher.run('env').stdout) == {
        'KF_PIPELINES_ENDPOINT': f'http://127.0.0.1:{api_port}',
    }
    assert launcher.interrupt() == 0


# The SDK links runs to KF_PIPELINES_UI_ENDPOINT when it is set. A shell
# that pointed at an installation with a UI kept that after "kfp local env"
# for one without, and runs submitted to the new API were linked to the old
# UI.
def test_env_for_an_installation_without_a_ui_clears_the_ui_endpoint(
    launcher: Launcher,
) -> None:
    api_port = _free_port()
    launcher.start('server', '--api-port', str(api_port))

    env = launcher.run('env')

    assert env.stdout.splitlines() == [
        f'export KF_PIPELINES_ENDPOINT=http://127.0.0.1:{api_port}',
        'unset KF_PIPELINES_UI_ENDPOINT',
    ]
    assert _exports(env.stdout) == {
        'KF_PIPELINES_ENDPOINT': f'http://127.0.0.1:{api_port}',
    }
    assert launcher.interrupt() == 0


def test_subprocess_executor_needs_no_docker(
    launcher: Launcher, tmp_path: pathlib.Path
) -> None:
    (tmp_path / 'tools' / 'docker').unlink()
    launcher.start('server', '--executor', 'subprocess')
    log = (launcher.data_dir / instance.LOGS / 'apiserver.log').read_text()
    # Tasks get virtual environments of the Python that runs the command.
    assert 'engine kfp' in log
    assert f'executor subprocess {sys.executable}' in log
    assert launcher.interrupt() == 0


def test_docker_is_the_default_executor(launcher: Launcher) -> None:
    launcher.start('server')
    log = (launcher.data_dir / instance.LOGS / 'apiserver.log').read_text()
    assert 'engine kfp' in log
    assert 'executor docker None' in log
    assert launcher.interrupt() == 0

    unknown = launcher.run('server', '--executor', 'kubernetes')
    assert unknown.returncode == 2
    assert "'kubernetes' is not one of 'docker', 'subprocess'" in unknown.stderr


def test_gc_reports_what_the_server_released(launcher: Launcher) -> None:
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


def test_gc_fails_when_something_is_still_held(launcher: Launcher) -> None:
    launcher.environment['FAKE_GARBAGE'] = 'kept'
    launcher.start('server')
    result = launcher.run('gc')
    assert result.returncode == 1
    assert 'Released 3 task attempts of 2 finished runs.' in result.stdout
    assert '1 runs still hold resources:' in result.stderr
    assert 'run-3: its workload has not stopped yet' in result.stderr
    assert launcher.interrupt() == 0


@contextlib.contextmanager
def _proxy() -> Iterator[Tuple[str, List[str]]]:
    """An HTTP proxy that forwards nothing and notes what it was asked for."""
    asked: List[str] = []

    class Handler(http.server.BaseHTTPRequestHandler):
        def do_GET(self) -> None:
            asked.append(self.path)
            self.send_error(502)

        do_POST = do_GET

        def log_message(self, *args: Any) -> None:
            pass

    server = http.server.HTTPServer(('127.0.0.1', 0), Handler)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    try:
        yield f'http://127.0.0.1:{server.server_port}', asked
    finally:
        server.shutdown()
        server.server_close()


# A proxy configured in the shell is for the outside world. The servers are
# on this machine, where a proxy cannot reach them: asked through it, a
# healthy server never looked ready, and "kfp local gc" got the proxy's
# answer.
def test_a_proxy_in_the_shell_is_not_asked_for_the_local_servers(
    launcher: Launcher,
) -> None:
    with _proxy() as (proxy, asked):
        launcher.environment['http_proxy'] = proxy
        for bypass in ('no_proxy', 'NO_PROXY'):
            launcher.environment.pop(bypass, None)

        launcher.begin('server')
        deadline = time.monotonic() + 60
        while _STARTED not in launcher.text() and not asked:
            assert launcher.process.poll() is None, launcher.text()
            assert time.monotonic() < deadline, launcher.text()
            time.sleep(0.05)
        assert not asked, 'the readiness probe went to the proxy'

        collected = launcher.run('gc')
        assert collected.returncode == 0, collected.stderr
        assert not asked, 'the garbage collection went to the proxy'
        assert launcher.interrupt() == 0


def _only_the_stand_ins(tmp_path: pathlib.Path) -> Dict[str, str]:
    """A PATH on which a tool the test removed is really not found.

    /usr/bin has a real docker on some machines and a real node on
    others.
    """
    return {'PATH': str(tmp_path / 'tools')}


def test_ui_without_node_starts_nothing(
    launcher: Launcher, tmp_path: pathlib.Path
) -> None:
    (tmp_path / 'tools' / 'node').unlink()
    result = launcher.run(
        'ui', '--no-browser', environment=_only_the_stand_ins(tmp_path)
    )
    assert result.returncode == 1
    assert 'needs Node.js' in result.stderr
    assert 'Traceback' not in result.stderr
    assert not (launcher.data_dir / instance.LOGS).exists()


def test_docker_must_be_running(
    launcher: Launcher, tmp_path: pathlib.Path
) -> None:
    docker = tmp_path / 'tools' / 'docker'
    docker.write_text(
        '#!/bin/sh\necho "Cannot connect to the Docker daemon" >&2\nexit 1\n'
    )
    result = launcher.run('server')
    assert result.returncode == 1
    assert 'Docker daemon is not reachable' in result.stderr
    assert 'Cannot connect to the Docker daemon' in result.stderr

    docker.unlink()
    result = launcher.run('server', environment=_only_the_stand_ins(tmp_path))
    assert result.returncode == 1
    assert 'docker command was not found' in result.stderr


def test_a_requested_port_that_is_taken_is_an_error(launcher: Launcher) -> None:
    with socket.socket() as taken:
        taken.bind(('127.0.0.1', 0))
        taken.listen()
        port = taken.getsockname()[1]
        result = launcher.run('server', '--api-port', str(port))
    assert result.returncode == 1
    assert f'Port {port} for the API is already in use' in result.stderr


# Each probe for a free port ends before the next one, so a port that is
# free passes for every listener it is tried for. The API server cannot
# listen twice on it.
def test_one_port_named_for_two_listeners_is_an_error(
    launcher: Launcher,
) -> None:
    port = str(_free_port())
    result = launcher.run('server', '--api-port', port, '--rpc-port', port)
    assert result.returncode == 1
    assert (
        f'Port {port} was given for both the API and the API (gRPC)'
        in result.stderr
    )
    assert launcher.servers() == []


# On a machine where 3003 is free, "kfp local server --api-port 3003" gave it
# to the API and then, as its default, to gRPC as well.
def test_a_port_named_for_one_listener_is_not_the_default_of_another(
    tmp_path: pathlib.Path,
    fake_payload: pathlib.Path,
    fake_tools: pathlib.Path,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    from kfp_local import runtime

    monkeypatch.setenv(payload_lib.PAYLOAD_ENV, str(fake_payload))
    monkeypatch.setenv('PATH', f'{fake_tools}{os.pathsep}/usr/bin:/bin')
    port = _free_port()
    monkeypatch.setattr(runtime, 'DEFAULT_RPC_PORT', port)

    def stop(url: str) -> bool:
        # It started; this ends the test.
        os.kill(os.getpid(), signal.SIGINT)
        return True

    out = io.StringIO()
    code = runtime.serve(
        runtime.Options(data_dir=str(tmp_path / 'data'), api_port=port),
        out=out,
        browser=stop,
    )

    assert code == 0
    assert f'KFP API: http://127.0.0.1:{port}' in out.getvalue()


# 65536 and -1 ended in a traceback from the socket probe. 0 started a server
# on a port of its own choosing while the launcher waited for port 0 to answer.
@pytest.mark.parametrize('port', ['65536', '-1', '0'])
def test_a_number_that_is_not_a_port_is_refused(
    launcher: Launcher, port: str
) -> None:
    result = launcher.run('server', f'--api-port={port}')
    assert result.returncode == 2
    assert "Invalid value for '--api-port'" in result.stderr
    assert '1<=x<=65535' in result.stderr
    assert 'Traceback' not in result.stderr
    assert launcher.servers() == []


def test_a_server_that_fails_to_start_shows_its_log(launcher: Launcher) -> None:
    result = launcher.run('server', environment={'FAKE_API_SERVER': 'fail'})
    assert result.returncode == 1
    assert 'The API server exited with code 3 while starting' in result.stderr
    assert 'cannot open the database' in result.stderr
    assert 'Traceback' not in result.stderr
    assert not (launcher.data_dir / instance.INSTANCE_FILE).exists()


def test_a_server_that_dies_stops_the_rest(launcher: Launcher) -> None:
    api_port, ui_port = _free_port(), _free_port()
    launcher.start(
        'ui',
        '--no-browser',
        '--api-port',
        str(api_port),
        '--ui-port',
        str(ui_port),
    )

    # The launcher records its servers in the order it starts them.
    api_server, _ = launcher.servers()
    os.kill(api_server, signal.SIGKILL)

    assert launcher.process.wait(timeout=30) == 1
    assert 'The API server exited unexpectedly' in launcher.text()
    with pytest.raises(OSError):
        _get(f'http://127.0.0.1:{ui_port}/')
    assert not (launcher.data_dir / instance.INSTANCE_FILE).exists()


# The UI server answers its readiness URL whether or not the API server is
# there. An API server that exits while the UI server is starting must not
# leave an installation that is announced as ready, and found by "kfp local
# env", with nothing behind its API endpoint.
def test_an_api_server_that_exits_while_the_ui_starts_is_not_announced(
    launcher: Launcher,
) -> None:
    launcher.environment['FAKE_API_SERVER'] = 'brief'
    launcher.environment['FAKE_UI_SERVER'] = 'slow'

    launcher.begin('ui', '--no-browser')

    assert launcher.process.wait(timeout=60) == 1
    assert 'The API server exited unexpectedly with code 5' in launcher.text()
    assert _STARTED not in launcher.text()
    assert 'KFP UI' not in launcher.text()
    assert not (launcher.data_dir / instance.INSTANCE_FILE).exists()


# The data directory can be a project's, with "kfp local ui --data-dir .",
# and whatever name the launcher's servers record themselves under in it, a
# project can have a file or a directory of that name. Under servers/ the
# launcher deleted the directory whenever it stopped. As instance.apiserver
# and instance.ui it deleted both files whenever it stopped, also the one of
# a server it had not started, and a record moved onto a directory of the
# name went inside it. The records are not in the data directory any more.
def test_nothing_in_the_data_directory_is_taken_for_a_record_of_a_server(
    launcher: Launcher,
) -> None:
    # Under every name the servers' own records ever had.
    theirs = [
        launcher.data_dir / 'servers' / 'inventory.yaml',
        launcher.data_dir / 'servers' / 'apiserver',
        launcher.data_dir / 'servers' / 'ui' / 'hosts.yaml',
        launcher.data_dir / 'instance.ui',
        launcher.data_dir / 'instance.apiserver' / 'notes.txt',
    ]
    for file in theirs:
        file.parent.mkdir(parents=True, exist_ok=True)
        file.write_text('theirs')

    def untouched() -> bool:
        return [file.read_text() for file in theirs] == ['theirs'] * 5

    for command, count in (('server', 1), ('ui', 2)):
        launcher.start(command, *(['--no-browser'] if command == 'ui' else []))
        servers = launcher.servers()
        assert len(servers) == count
        assert untouched(), f'while "kfp local {command}" ran'
        # Each of them recorded itself, somewhere else.
        data_dir = instance.resolve_data_dir(str(launcher.data_dir))
        records = [
            instance.server_record(data_dir, server)
            for server in instance.SERVERS[:count]
        ]
        assert launcher.data_dir not in records[0].parents
        assert [int(record.read_text().split()[0]) for record in records] == (
            servers
        )
        assert launcher.interrupt() == 0
        assert all(_gone(pid) for pid in servers)
        assert untouched(), f'after "kfp local {command}" stopped'
        # What the servers recorded is gone with them.
        assert not any(record.exists() for record in records)

    instance.delete_data(data_dir)
    assert untouched(), 'after the data was deleted'
    assert not (launcher.data_dir / instance.LOGS).exists()


# Closing the terminal ends the launcher with SIGHUP. Its servers run in
# sessions of their own and would stay behind.
def test_closing_the_terminal_stops_the_servers(launcher: Launcher) -> None:
    api_port = _free_port()
    launcher.start('ui', '--no-browser', '--api-port', str(api_port))
    servers = launcher.servers()
    assert len(servers) == 2

    launcher.process.send_signal(signal.SIGHUP)

    assert launcher.process.wait(timeout=30) == 0
    assert all(_gone(pid) for pid in servers)
    assert not (launcher.data_dir / instance.INSTANCE_FILE).exists()


def test_a_stop_request_during_startup_stops_what_has_started(
    launcher: Launcher,
) -> None:
    launcher.environment['FAKE_API_SERVER'] = 'slow'
    launcher.begin('server')
    deadline = time.monotonic() + 30
    while not launcher.servers():
        assert launcher.process.poll() is None, launcher.text()
        assert time.monotonic() < deadline, launcher.text()
        time.sleep(0.05)
    (server,) = launcher.servers()
    launcher.started_servers.append(server)

    # "kfp local env" does not hand out an endpoint nothing answers on yet.
    env = launcher.run('env')
    assert env.returncode == 1
    assert env.stdout == ''
    assert 'still starting' in env.stderr

    launcher.process.send_signal(signal.SIGTERM)

    assert launcher.process.wait(timeout=30) == 0
    assert _gone(server), 'the API server outlived its launcher'
    assert 'Stopping...' in launcher.text()
    assert not (launcher.data_dir / instance.INSTANCE_FILE).exists()


# A launcher that is killed cannot stop its servers. The next one over the
# same data must not start a second API server next to the first: they
# would share the database.
def test_servers_of_a_killed_launcher_are_stopped_by_the_next(
    launcher: Launcher,
) -> None:
    api_port = _free_port()
    launcher.start('server', '--api-port', str(api_port))
    (orphan,) = launcher.servers()
    launcher.started_servers.append(orphan)
    launcher.process.kill()
    launcher.process.wait()
    assert _exists(orphan)
    assert launcher.run('env').returncode == 1

    launcher.start('server', '--api-port', str(api_port))

    assert 'Stopped 1 server processes' in launcher.text()
    assert _gone(orphan)
    (replacement,) = launcher.servers()
    assert replacement != orphan
    assert launcher.run('env').returncode == 0
    assert launcher.interrupt() == 0


# Two launchers started at the same moment both found no installation
# recorded, since each records its own only after looking, and both started
# a worker over the same database.
# A directory that holds somebody's logs or artifacts under the names an
# installation uses is not started over: those would become the
# installation's, to write into and to delete with its data. It is left
# exactly as it is, without so much as a lock file. A directory without
# such names is set up, and marked as the launcher's from then on.
def test_a_directory_with_somebody_elses_data_is_not_started_over(
    launcher: Launcher,
) -> None:
    (launcher.data_dir / instance.LOGS).mkdir(parents=True)
    (launcher.data_dir / instance.LOGS / 'training.log').write_text('theirs')
    (launcher.data_dir / 'train.py').write_text('print("training")')
    before = sorted(entry.name for entry in launcher.data_dir.iterdir())

    refused = launcher.run('server')

    assert refused.returncode == 1
    assert (
        'was not set up by "kfp local" and already holds logs' in refused.stderr
    )
    assert 'Use an empty directory' in refused.stderr
    assert 'Traceback' not in refused.stderr
    assert launcher.servers() == []
    assert sorted(entry.name for entry in launcher.data_dir.iterdir()) == before
    assert (
        launcher.data_dir / instance.LOGS / 'training.log'
    ).read_text() == 'theirs'

    # Without what an installation would take for its own, the same
    # directory is set up, and other files in it are nobody's business.
    shutil.rmtree(launcher.data_dir / instance.LOGS)
    launcher.start('server')
    assert instance.is_installation(launcher.data_dir)
    assert launcher.interrupt() == 0
    assert (launcher.data_dir / 'train.py').exists()
    # And started again, with its own logs and database there by now.
    launcher.start('server')
    assert launcher.interrupt() == 0


def test_a_second_launcher_over_the_same_data_starts_nothing(
    launcher: Launcher,
) -> None:
    launcher.data_dir.mkdir(parents=True)
    # The first launcher, at any point between looking at the directory and
    # recording itself.
    with instance.exclusive(launcher.data_dir):
        second = launcher.run('server')
        assert second.returncode == 1
        assert 'already running over' in second.stderr
        assert 'just starting or stopping' in second.stderr
        assert launcher.servers() == []
        assert not (launcher.data_dir / instance.LOGS).exists()

    # Once the first is gone, the directory is free again.
    launcher.start('server')
    blocked = launcher.run('server')
    assert blocked.returncode == 1
    assert f'process {launcher.process.pid}' in blocked.stderr
    assert launcher.interrupt() == 0
    launcher.start('server')
    assert launcher.interrupt() == 0


# A launcher can die after starting the API server and before recording
# its process ID. Its lock on the directory goes with it, the server stays,
# and the record does not list it. The server holds a lock of its own, with
# the ID of the launch it belongs to, which the launcher recorded before it
# started anything: the next launcher recognizes the server by that, also
# when the server left no record of itself, as the servers of an older
# "kfp local" did not.
def test_a_server_its_launcher_did_not_get_to_record_is_stopped_by_the_next(
    launcher: Launcher,
) -> None:
    api_port = _free_port()
    launcher.start('server', '--api-port', str(api_port))
    (unrecorded,) = launcher.servers()
    launcher.started_servers.append(unrecorded)
    launcher.process.kill()
    launcher.process.wait()
    # As if it had died one step earlier: the launch is recorded, the
    # server is not.
    record_file = launcher.data_dir / instance.INSTANCE_FILE
    record = json.loads(record_file.read_text())
    assert record['launch_id']
    record['servers'] = []
    record_file.write_text(json.dumps(record))
    _remove_what_the_servers_recorded(launcher)
    assert _exists(unrecorded)

    # Other ports, so nothing but the lock stands in the way of a second
    # server.
    launcher.start('server')

    assert 'Stopped 1 server processes' in launcher.text()
    assert _gone(unrecorded), 'two servers execute runs over one database'
    (replacement,) = launcher.servers()
    assert replacement != unrecorded
    assert launcher.interrupt() == 0


def _as_if_no_server_was_recorded(launcher: Launcher) -> None:
    """Rewrites the record of a killed launcher as it is when the launcher dies
    after starting its servers and before recording them."""
    record_file = launcher.data_dir / instance.INSTANCE_FILE
    record = json.loads(record_file.read_text())
    assert record['launch_id']
    record['servers'] = []
    record_file.write_text(json.dumps(record))


# The lock tells of such a server only once the server holds it, which is
# late in its start. A launcher that came before that found no server in the
# record and the lock free, took the old launch for over and deleted its
# record. The old server then went on to start beside the new one, and no
# later start could tell that it was one of "kfp local".
def test_a_server_that_was_not_recorded_is_stopped_before_it_holds_its_lock(
    launcher: Launcher,
) -> None:
    # Long in starting: it has not taken its lock when the next one looks.
    launcher.environment['FAKE_API_SERVER'] = 'slow'
    launcher.begin('server')
    deadline = time.monotonic() + 30
    while not launcher.servers():
        assert launcher.process.poll() is None, launcher.text()
        assert time.monotonic() < deadline, launcher.text()
        time.sleep(0.05)
    (unrecorded,) = launcher.servers()
    launcher.started_servers.append(unrecorded)
    launcher.process.kill()
    launcher.process.wait()
    _as_if_no_server_was_recorded(launcher)
    del launcher.environment['FAKE_API_SERVER']

    launcher.start('server')

    assert 'Stopped 1 server processes' in launcher.text()
    assert _gone(unrecorded), 'the server of the old launch is still starting'
    assert launcher.interrupt() == 0


# The UI server holds no lock at all. Not recorded, it stayed on its port
# for good, serving the UI of an installation that had been restarted.
def test_a_ui_server_that_was_not_recorded_is_stopped_by_the_next_start(
    launcher: Launcher,
) -> None:
    ui_port = _free_port()
    launcher.start('ui', '--no-browser', '--ui-port', str(ui_port))
    unrecorded = launcher.servers()
    assert len(unrecorded) == 2
    launcher.started_servers.extend(unrecorded)
    launcher.process.kill()
    launcher.process.wait()
    _as_if_no_server_was_recorded(launcher)
    # Another command reads the list of installations meanwhile, and takes
    # this one off it. What the servers recorded is beside the list, and
    # not a part of it.
    listing = subprocess.run(
        [sys.executable, '-m', 'kfp_local', 'env'],
        env=launcher.environment,
        capture_output=True,
        text=True,
        timeout=60,
        check=False,
    )
    assert listing.returncode == 1
    assert 'No local installation is running' in listing.stderr

    launcher.start('server')

    assert 'Stopped 2 server processes' in launcher.text()
    assert all(_gone(pid) for pid in unrecorded)
    with pytest.raises(OSError):
        _get(f'http://127.0.0.1:{ui_port}/')
    assert launcher.interrupt() == 0


# The servers record themselves outside the data directory, where this
# user's installations are listed, and where that is depends on
# XDG_STATE_HOME. A launcher started from a shell with another one looked
# for the records of the launcher before it in another place, found none,
# and took the old launch for over with a server of it still on its port.
# Where the records of a launch are is recorded with the launch.
def test_servers_that_recorded_themselves_are_found_from_another_state_home(
    launcher: Launcher, tmp_path: pathlib.Path
) -> None:
    ui_port = _free_port()
    launcher.start('ui', '--no-browser', '--ui-port', str(ui_port))
    unrecorded = launcher.servers()
    assert len(unrecorded) == 2
    launcher.started_servers.extend(unrecorded)
    launcher.process.kill()
    launcher.process.wait()
    _as_if_no_server_was_recorded(launcher)
    data_dir = instance.resolve_data_dir(str(launcher.data_dir))
    records = [
        instance.server_record(data_dir, server) for server in instance.SERVERS
    ]
    assert all(record.exists() for record in records)

    launcher.environment['XDG_STATE_HOME'] = str(tmp_path / 'another-state')
    launcher.start('server')

    assert 'Stopped 2 server processes' in launcher.text()
    assert all(_gone(pid) for pid in unrecorded)
    with pytest.raises(OSError):
        _get(f'http://127.0.0.1:{ui_port}/')
    # The records of the old launch are removed where they were.
    assert not any(record.exists() for record in records)
    assert launcher.interrupt() == 0


# Once the servers of an earlier launcher are stopped, what they recorded of
# themselves is of no use to anybody. Where it is in the state directory of
# another environment, and cannot be removed from there, on a volume that
# is mounted for reading only say, that is no reason not to start: the
# launcher ended there, with the old servers stopped and none started.
@pytest.mark.skipif(os.geteuid() == 0, reason='root may write anywhere')
def test_a_start_goes_on_when_old_records_of_servers_cannot_be_removed(
    launcher: Launcher, tmp_path: pathlib.Path
) -> None:
    launcher.start('ui', '--no-browser')
    left = launcher.servers()
    assert len(left) == 2
    launcher.started_servers.extend(left)
    launcher.process.kill()
    launcher.process.wait()
    data_dir = instance.resolve_data_dir(str(launcher.data_dir))
    records = [
        instance.server_record(data_dir, server) for server in instance.SERVERS
    ]
    assert all(record.exists() for record in records)
    os.chmod(instance.records_directory(), 0o500)
    try:
        launcher.environment['XDG_STATE_HOME'] = str(tmp_path / 'another-state')
        launcher.start('server')

        assert 'Stopped 2 server processes' in launcher.text()
        assert all(_gone(pid) for pid in left)
        # Said, with the files, and nothing more.
        assert 'Warning' in launcher.text()
        assert all(str(record) in launcher.text() for record in records)
        assert 'Traceback' not in launcher.text()
        assert all(record.exists() for record in records)
        assert launcher.interrupt() == 0
    finally:
        os.chmod(instance.records_directory(), 0o700)


# The record of the dead launcher is all that says which launch that was.
# It was deleted once the recorded servers were stopped, before the server
# that was not recorded. A restart that was interrupted in between, with
# Ctrl+C while it waited for that server, left the server running with
# nothing to recognize it by, and every later start refused to stop it.
def test_an_interrupted_restart_still_knows_the_server_it_was_stopping(
    launcher: Launcher,
    fake_payload: pathlib.Path,
    fake_tools: pathlib.Path,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    from kfp_local import runtime

    launcher.start('server')
    (unrecorded,) = launcher.servers()
    launcher.started_servers.append(unrecorded)
    launcher.process.kill()
    launcher.process.wait()
    record_file = launcher.data_dir / instance.INSTANCE_FILE
    record = json.loads(record_file.read_text())
    record['servers'] = []
    record_file.write_text(json.dumps(record))
    # Known by its lock alone.
    _remove_what_the_servers_recorded(launcher)

    def interrupted(*args: Any, **kwargs: Any) -> Optional[int]:
        raise KeyboardInterrupt

    monkeypatch.setenv(payload_lib.PAYLOAD_ENV, str(fake_payload))
    monkeypatch.setenv('PATH', f'{fake_tools}{os.pathsep}/usr/bin:/bin')
    with monkeypatch.context() as patch:
        patch.setattr(instance, 'stop_unrecorded_server', interrupted)
        with pytest.raises(KeyboardInterrupt):
            runtime.serve(
                runtime.Options(
                    data_dir=str(launcher.data_dir),
                    with_ui=False,
                    open_browser=False,
                ),
                out=io.StringIO(),
            )

    assert _exists(unrecorded)
    left = instance.read_record(launcher.data_dir)
    assert left is not None, 'the launch of the server was forgotten'
    assert left.launch_id == record['launch_id']

    launcher.start('server')

    assert 'Stopped 1 server processes' in launcher.text()
    assert _gone(unrecorded), 'two servers execute runs over one database'
    assert launcher.interrupt() == 0
    assert not record_file.exists()


# A server that executes pipelines over the data and that no launcher is
# known to have started is somebody else's: one started by hand, say. It is
# busy, which is a reason not to start, and no reason to stop it.
def test_a_server_nobody_recorded_is_not_stopped(launcher: Launcher) -> None:
    launcher.start('server')
    (independent,) = launcher.servers()
    launcher.started_servers.append(independent)
    launcher.process.kill()
    launcher.process.wait()
    # No record of any launch: nothing ties the server to "kfp local".
    (launcher.data_dir / instance.INSTANCE_FILE).unlink()

    refused = launcher.run('server')

    assert refused.returncode == 1
    assert f'by process {independent}' in refused.stderr
    assert 'Nothing says that "kfp local" started it' in refused.stderr
    assert f'kill {independent}' in refused.stderr
    assert _exists(independent), 'a server it could not identify was stopped'

    # Nor is a server of another launch than the one on record.
    (launcher.data_dir / instance.INSTANCE_FILE).write_text(
        json.dumps(
            {
                'pid': launcher.process.pid,
                'api_endpoint': 'http://127.0.0.1:1',
                'ui_endpoint': None,
                'data_dir': str(launcher.data_dir),
                'started': 'Mon Jan  1 00:00:00 2001',
                'ready': False,
                'launch_id': 'another-launch',
            }
        )
    )
    refused = launcher.run('server')
    assert refused.returncode == 1
    assert 'Nothing says that "kfp local" started it' in refused.stderr
    assert _exists(independent)


def test_what_holds_the_installation_and_is_not_a_server_is_left_alone(
    launcher: Launcher,
) -> None:
    import fcntl

    launcher.data_dir.mkdir(parents=True)
    # An installation's directory, over which something else executes
    # pipelines by now.
    (launcher.data_dir / instance.MARKER_FILE).write_text(instance.MARKER_TEXT)
    lock = instance.worker_lock_path(launcher.data_dir)
    with open(lock, 'a+') as held:
        fcntl.flock(held, fcntl.LOCK_EX | fcntl.LOCK_NB)
        held.write(str(os.getpid()) + '\n\n')
        held.flush()

        result = launcher.run('server')

    assert result.returncode == 1
    assert 'Nothing says that "kfp local" started it' in result.stderr
    assert f'process {os.getpid()}' in result.stderr
    assert launcher.servers() == []


# The API server stages its tasks where RUNTIME_STAGINGROOT says, and the
# launcher handed it the one of the user's shell with the rest of the
# environment. The staging directory under the data directory is where
# deleting the data looks for tasks that may still be running: it found
# none, and deleted the database under a container that went on.
def test_tasks_are_staged_under_the_data_directory_whatever_the_shell_says(
    launcher: Launcher, tmp_path: pathlib.Path
) -> None:
    elsewhere = tmp_path / 'elsewhere'
    launcher.environment['RUNTIME_STAGINGROOT'] = str(elsewhere)
    launcher.environment['FAKE_TASK'] = 'running'
    launcher.start('server')
    assert launcher.interrupt() == 0
    data_dir = instance.resolve_data_dir(str(launcher.data_dir))

    with pytest.raises(instance.InstanceError) as unreleased:
        instance.delete_data(data_dir)

    assert 'have not been released' in str(unreleased.value)
    assert 'attempt-of-a-running-task' in str(unreleased.value)
    assert (data_dir / instance.LOGS / 'apiserver.log').exists()
    assert not elsewhere.exists()


# RUNTIME_WORKER=external tells an API server that an independent worker
# executes its runs. The launcher starts no such worker, and handed the
# setting of the user's shell on with the rest of the environment: the server
# was healthy, accepted runs, and left every one of them pending.
def test_the_server_executes_runs_itself_whatever_the_shell_says(
    launcher: Launcher,
) -> None:
    launcher.environment['RUNTIME_WORKER'] = 'external'
    launcher.start('server')
    (server,) = launcher.servers()

    log = (launcher.data_dir / instance.LOGS / 'apiserver.log').read_text()
    assert 'worker embedded' in log
    # And holds the installation as its worker.
    lock = instance.worker_lock_path(
        instance.resolve_data_dir(str(launcher.data_dir))
    )
    assert lock.read_text().split()[0] == str(server)
    assert launcher.interrupt() == 0


# The API server does not start over a database whose links do not come to
# an end: such a database has no name to lock it by. The launcher named the
# lock beside the link all the same, found it free, and started the server.
def test_no_server_is_started_over_a_database_whose_links_do_not_end(
    launcher: Launcher,
) -> None:
    launcher.data_dir.mkdir(parents=True)
    # An installation's directory, in which the database was since made a
    # link.
    (launcher.data_dir / instance.MARKER_FILE).write_text(instance.MARKER_TEXT)
    database = launcher.data_dir / instance.DATABASE
    database.symlink_to(database)

    launcher.begin('server')

    assert launcher.process.wait(timeout=20) == 1
    assert 'do not come to an end' in launcher.text()
    assert 'Traceback' not in launcher.text()
    assert launcher.servers() == []
    assert not (launcher.data_dir / instance.LOGS).exists()


def test_a_server_that_ignores_the_stop_request_is_killed(
    launcher: Launcher,
) -> None:
    launcher.environment['FAKE_API_SERVER'] = 'stubborn'
    launcher.environment['KFP_LOCAL_STOP_TIMEOUT_SECONDS'] = '1'
    launcher.start('server')
    (server,) = launcher.servers()

    assert launcher.interrupt() == 0
    assert _gone(server)


def test_env_and_gc_find_the_only_installation_and_ask_which_of_two(
    launcher: Launcher,
    tmp_path: pathlib.Path,
    fake_payload: pathlib.Path,
    fake_tools: pathlib.Path,
) -> None:

    def anywhere(command: str) -> subprocess.CompletedProcess:
        return subprocess.run(
            [sys.executable, '-m', 'kfp_local', command],
            env=launcher.environment,
            capture_output=True,
            text=True,
            timeout=60,
            check=False,
        )

    first_port, second_port = _free_port(), _free_port()
    # Not over the default data directory, and not named to env.
    launcher.start('server', '--api-port', str(first_port))
    found = anywhere('env')
    assert found.returncode == 0, found.stderr
    assert _exports(found.stdout) == {
        'KF_PIPELINES_ENDPOINT': f'http://127.0.0.1:{first_port}',
    }
    assert anywhere('gc').returncode == 0

    other = tmp_path / 'other'
    other.mkdir()
    second = Launcher(other, fake_payload, fake_tools)
    try:
        second.start('server', '--api-port', str(second_port))

        ambiguous = anywhere('env')
        assert ambiguous.returncode == 1
        assert ambiguous.stdout == ''
        assert '2 local installations are running' in ambiguous.stderr
        # As they can be pasted into a shell, also with a space in them.
        for data_dir in (launcher.data_dir, second.data_dir):
            assert (
                f'--data-dir {shlex.quote(str(data_dir))}' in ambiguous.stderr
            )
        assert anywhere('gc').returncode == 1

        named = second.run('env')
        assert _exports(named.stdout) == {
            'KF_PIPELINES_ENDPOINT': f'http://127.0.0.1:{second_port}',
        }
        assert second.interrupt() == 0
    finally:
        second.clean_up()

    assert anywhere('env').returncode == 0
    assert launcher.interrupt() == 0


def test_ui_opens_the_browser_once_it_is_ready(
    launcher: Launcher, tmp_path: pathlib.Path
) -> None:
    opened = tmp_path / 'opened'
    browser = tmp_path / 'tools' / 'browser'
    browser.write_text(f'#!/bin/sh\necho "$1" > {shlex.quote(str(opened))}\n')
    browser.chmod(0o755)
    # What Python's webbrowser module runs first.
    launcher.environment['BROWSER'] = str(browser)
    ui_port = _free_port()

    launcher.start('ui', '--ui-port', str(ui_port))

    deadline = time.monotonic() + 10
    while not opened.exists() and time.monotonic() < deadline:
        time.sleep(0.05)
    assert opened.read_text().strip() == f'http://127.0.0.1:{ui_port}'
    assert launcher.interrupt() == 0


# A browser that runs in the foreground, a text browser say, keeps the call
# that opens it until it is closed. The launcher waited in that call before
# it began to watch its servers: asked to stop meanwhile, it noted the
# request and went on waiting for the browser, with the servers running.
def test_a_browser_that_stays_open_does_not_keep_the_servers_running(
    launcher: Launcher, tmp_path: pathlib.Path
) -> None:
    opened = tmp_path / 'opened'
    browser = tmp_path / 'tools' / 'browser'
    browser.write_text(
        f'#!/bin/sh\necho $$ > {shlex.quote(str(opened))}\nexec sleep 60\n'
    )
    browser.chmod(0o755)
    launcher.environment['BROWSER'] = str(browser)
    launcher.start('ui')
    deadline = time.monotonic() + 10
    while not (opened.exists() and opened.read_text().strip()):
        assert time.monotonic() < deadline, 'the browser was not opened'
        time.sleep(0.05)
    servers = launcher.servers()
    assert len(servers) == 2
    try:
        launcher.process.send_signal(signal.SIGTERM)

        assert launcher.process.wait(timeout=15) == 0
        assert all(_gone(pid) for pid in servers)
        assert 'Stopping...' in launcher.text()
    finally:
        os.kill(int(opened.read_text()), signal.SIGKILL)


def test_a_browser_that_cannot_be_opened_is_a_warning(
    tmp_path: pathlib.Path,
    fake_payload: pathlib.Path,
    fake_tools: pathlib.Path,
    monkeypatch: pytest.MonkeyPatch,
    capsys: pytest.CaptureFixture[str],
) -> None:
    from kfp_local import runtime

    monkeypatch.setenv(payload_lib.PAYLOAD_ENV, str(fake_payload))
    monkeypatch.setenv('PATH', f'{fake_tools}{os.pathsep}/usr/bin:/bin')
    asked = []

    def no_browser(url: str) -> bool:
        asked.append(url)
        # The server goes on; this ends the test.
        os.kill(os.getpid(), signal.SIGINT)
        raise RuntimeError('no display')

    out = io.StringIO()
    code = runtime.serve(
        runtime.Options(
            data_dir=str(tmp_path / 'data'),
            with_ui=True,
            open_browser=True,
            executor=runtime.DOCKER,
        ),
        out=out,
        browser=no_browser,
    )

    assert code == 0
    assert len(asked) == 1 and asked[0] in out.getvalue()
    # The browser is opened beside the watch over the servers, so the
    # warning is not tied to the end of the command.
    warning, deadline = '', time.monotonic() + 10
    while 'could not open' not in warning and time.monotonic() < deadline:
        warning += capsys.readouterr().err
        time.sleep(0.01)
    assert f'could not open a browser; open {asked[0]}' in warning
