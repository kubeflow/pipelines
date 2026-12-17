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
"""A stand-in payload, so the launcher is tested without Go, Node.js or
Docker."""

import json
import pathlib
import shlex
import stat
import sys
import textwrap

import pytest
from kfp_local import payload as payload_lib

# Serves the readiness URL on the port given the way the real server takes
# it. FAKE_API_SERVER=fail makes it exit during startup instead, slow makes
# it take a minute to start, stubborn makes it ignore a request to stop, and
# brief makes it exit shortly after it said it was ready. FAKE_TASK=running
# makes it stage a task that it leaves running.
_API_SERVER = """\
import http.server, json, os, sys
import signal, threading, time
if os.environ.get('FAKE_API_SERVER') == 'fail':
    print('cannot open the database')
    sys.exit(3)
if os.environ.get('FAKE_API_SERVER') == 'slow':
    # Still migrating its database, say.
    time.sleep(60)
if os.environ.get('FAKE_API_SERVER') == 'stubborn':
    signal.signal(signal.SIGTERM, signal.SIG_IGN)
# As the real server: it executes runs itself unless RUNTIME_WORKER says that
# an independent worker does. Then one worker per database, by a lock it
# holds beside the database for as long as it runs, with its process ID and
# the ID of the launch it was started for.
import fcntl
worker = os.environ.get('RUNTIME_WORKER') or 'embedded'
print('worker', worker, flush=True)
if worker == 'embedded':
    lock = os.environ['DBCONFIG_SQLITECONFIG_PATH'] + '.worker.lock'
    held = open(lock, 'a+')
    try:
        fcntl.flock(held, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except OSError:
        print('process', open(lock).read().split()[0], 'already executes the runs of this installation')
        sys.exit(4)
    held.truncate(0)
    held.write(str(os.getpid()) + '\\n' + os.environ.get('KFP_RUNTIME_LAUNCH_ID', '') + '\\n')
    held.flush()
# As the real server: each task attempt has a directory under the staging
# root, which is beside the artifacts unless the server is told another one.
# FAKE_TASK=running leaves one there, as a task does that is still running
# when the server is stopped.
if os.environ.get('FAKE_TASK') == 'running':
    staging = os.environ.get('RUNTIME_STAGINGROOT') or os.path.join(
        os.path.dirname(os.environ['OBJECTSTORECONFIG_LOCALROOT']), 'runtime', 'staging')
    os.makedirs(os.path.join(staging, 'attempt-of-a-running-task'))
port = next(int(a.rsplit(':', 1)[1]) for a in sys.argv if a.startswith('--httpPortFlag='))
# The real server has a second listener, for gRPC. Nothing is served on this
# one. It takes the port, so that a launcher which gives both listeners the
# same port fails here as it does there.
import socket
grpc = socket.socket()
grpc.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
grpc.bind(('127.0.0.1', next(int(a.rsplit(':', 1)[1]) for a in sys.argv if a.startswith('--rpcPortFlag='))))
grpc.listen()
class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200 if self.path == '/apis/v2/healthz' else 404)
        self.end_headers()
        if os.environ.get('FAKE_API_SERVER') == 'brief':
            threading.Timer(0.5, os._exit, [5]).start()
    def do_POST(self):
        if self.path != '/apis/v2/runtime/garbage-collection':
            self.send_response(404)
            self.end_headers()
            return
        kept = {'run-3': 'its workload has not stopped yet'} if os.environ.get('FAKE_GARBAGE') == 'kept' else {}
        body = json.dumps({'settled': ['run-1', 'run-2'], 'kept': kept, 'attempts': 3}).encode()
        self.send_response(200)
        self.send_header('Content-Type', 'application/json')
        self.end_headers()
        self.wfile.write(body)
    def log_message(self, *args):
        pass
print('fake API server on', port, flush=True)
print('engine', os.environ.get('RUNTIME_ENGINE'), flush=True)
print('executor', os.environ.get('RUNTIME_EXECUTOR'), os.environ.get('RUNTIME_SUBPROCESS_PYTHON'), flush=True)
http.server.HTTPServer(('127.0.0.1', port), Handler).serve_forever()
"""

# Run by the fake node below: <script> <static directory> <port>. Like the
# real UI server, it is ready whether or not the API server is there.
# FAKE_UI_SERVER=slow makes it take a few seconds to start.
_UI_SERVER = """\
import http.server, os, sys, time
if os.environ.get('FAKE_UI_SERVER') == 'slow':
    time.sleep(3)
class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.end_headers()
        self.wfile.write(os.environ.get('ARTIFACTS_LOCAL_ROOT', '').encode())
    def log_message(self, *args):
        pass
http.server.HTTPServer((os.environ['FRONTEND_SERVER_LISTEN_HOST'], int(sys.argv[2])), Handler).serve_forever()
"""


@pytest.fixture(autouse=True)
def own_state(
    tmp_path_factory: pytest.TempPathFactory, monkeypatch: pytest.MonkeyPatch
) -> pathlib.Path:
    """Keeps the list of running installations out of the home directory, and
    one test's installations out of another's."""
    state = tmp_path_factory.mktemp('state')
    monkeypatch.setenv('XDG_STATE_HOME', str(state))
    return state


def _executable(path: pathlib.Path, content: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(content)
    path.chmod(path.stat().st_mode | stat.S_IXUSR)


def _run_python(*arguments: str) -> str:
    """Returns a shell script that runs this Python with the arguments, then
    with its own.

    The path of the interpreter can contain a space, when the virtual
    environment is under a directory that has one. A "#!" line cannot
    name such an interpreter, and an unquoted command line splits it.
    """
    command = ' '.join(
        shlex.quote(word) for word in (sys.executable, *arguments)
    )
    return f'#!/bin/sh\nexec {command} "$@"\n'


@pytest.fixture
def fake_payload(tmp_path: pathlib.Path) -> pathlib.Path:
    """A payload directory whose servers are small Python programs."""
    root = tmp_path / 'payload'
    program = root / 'bin' / 'apiserver.py'
    _executable(root / 'bin' / 'apiserver', _run_python(str(program)))
    program.write_text(_API_SERVER)
    (root / 'config').mkdir()
    (root / 'config' / 'config.json').write_text('{}')
    (root / 'ui' / 'client').mkdir(parents=True)
    (root / 'ui' / 'server' / 'dist').mkdir(parents=True)
    (root / 'ui' / 'server' / 'dist' / 'server.js').write_text(_UI_SERVER)
    (root / 'manifest.json').write_text(
        json.dumps(
            {
                'platform': payload_lib.current_platform(),
                'node_major': 24,
            }
        )
    )
    return root


@pytest.fixture
def fake_tools(tmp_path: pathlib.Path) -> pathlib.Path:
    """A directory for PATH with a docker that is running and a recent node."""
    tools = tmp_path / 'tools'
    _executable(tools / 'docker', '#!/bin/sh\necho 27.0.0\n')
    _executable(
        tools / 'node',
        textwrap.dedent(f"""\
            #!/bin/sh
            if [ "$1" = "--version" ]; then echo "${{FAKE_NODE_VERSION:-v24.1.0}}"; exit 0; fi
            exec {shlex.quote(sys.executable)} "$@"
            """),
    )
    return tools
