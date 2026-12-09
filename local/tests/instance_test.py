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
import socket
import subprocess
import sys

import pytest
from kfp_local import instance


def test_default_data_dir_follows_xdg(monkeypatch, tmp_path):
    monkeypatch.setenv('XDG_DATA_HOME', str(tmp_path))
    assert instance.default_data_dir() == tmp_path / 'kfp-local'

    # A relative XDG_DATA_HOME is invalid by the specification and ignored.
    monkeypatch.setenv('XDG_DATA_HOME', 'relative')
    monkeypatch.setattr(pathlib.Path, 'home', lambda: tmp_path / 'home')
    assert instance.default_data_dir() == (
        tmp_path / 'home' / '.local' / 'share' / 'kfp-local'
    )


def test_resolve_data_dir_is_absolute(monkeypatch, tmp_path):
    monkeypatch.chdir(tmp_path)
    resolved = instance.resolve_data_dir('data')
    assert resolved.is_absolute()
    assert resolved == pathlib.Path(os.getcwd()) / 'data'


@pytest.mark.parametrize('name', ['50%', 'run#1', 'what?'])
def test_resolve_data_dir_rejects_what_an_artifact_uri_cannot_carry(
    tmp_path, name
):
    with pytest.raises(instance.InstanceError, match='artifact locations'):
        instance.resolve_data_dir(str(tmp_path / name))


def test_instance_file_round_trip(tmp_path):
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


def test_instance_file_of_a_dead_process_is_ignored(tmp_path):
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


def test_unreadable_instance_file_is_ignored(tmp_path):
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


def test_a_listening_port_is_not_free():
    with _listener() as listener:
        port = listener.getsockname()[1]
        assert not instance.port_is_free(port)
        # The preferred port is taken, so another one is chosen.
        assert instance.free_port(port) != port
    assert instance.port_is_free(port)
    assert instance.free_port(port) == port


def test_a_port_is_free_right_after_its_server_stopped():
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
