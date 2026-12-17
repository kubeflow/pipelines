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
"""Assembles and runs a local Kubeflow Pipelines installation."""

import dataclasses
import json
import os
import pathlib
import subprocess
import sys
import threading
import urllib.error
import urllib.request
import uuid
import webbrowser
from typing import (
    IO,
    Callable,
    Dict,
    List,
    Optional,
    Sequence,
    TextIO,
    Tuple,
)

from kfp_local import instance, supervisor
from kfp_local import payload as payload_lib

DEFAULT_UI_PORT = 3000
DEFAULT_API_PORT = 3002
DEFAULT_RPC_PORT = 3003
LOOPBACK = '127.0.0.1'

# How tasks run: each in its container image, or as a Python process on this
# machine.
DOCKER = 'docker'
SUBPROCESS = 'subprocess'
EXECUTORS = (DOCKER, SUBPROCESS)
DEFAULT_EXECUTOR = DOCKER

# The namespace recorded on runs. A local installation has a single user and
# no namespaces; the API server only needs the value to be set.
NAMESPACE = 'local'


@dataclasses.dataclass(frozen=True)
class Options:
    """What the user asked for."""

    data_dir: Optional[str] = None
    api_port: Optional[int] = None
    rpc_port: Optional[int] = None
    ui_port: Optional[int] = None
    with_ui: bool = True
    open_browser: bool = True
    executor: str = DEFAULT_EXECUTOR


def choose_ports(
    listeners: Sequence[Tuple[str, Optional[int], int]],
) -> List[int]:
    """Returns a port for each listener, no two of them the same.

    A port the user named must be available: silently moving it would break
    whatever they configured to use it. A listener without one gets its
    default, or a free port when the default is taken, be it by another
    program or by a port the user named for another listener.

    Args:
      listeners: For each listener its name, the port the user named for
        it, if any, and its default port.

    Returns:
      The ports, in the order of the listeners.

    Raises:
      InstanceError: If a named port is in use, or named twice.
    """
    chosen: Dict[str, int] = {}
    for name, requested, _ in listeners:
        if requested is None:
            continue
        for other, port in chosen.items():
            if port == requested:
                raise instance.InstanceError(
                    f'Port {requested} was given for both the {other} and '
                    f'the {name}. Each needs a port of its own.'
                )
        if not instance.port_is_free(requested):
            raise instance.InstanceError(
                f'Port {requested} for the {name} is already in use on '
                f'{LOOPBACK}. Choose another one, or omit the option to let '
                'one be picked.'
            )
        chosen[name] = requested
    for name, requested, default in listeners:
        if requested is None:
            chosen[name] = instance.free_port(
                default, taken=list(chosen.values())
            )
    return [chosen[name] for name, _, _ in listeners]


def check_docker(docker: Optional[str]) -> None:
    """Fails with what to do when pipelines could not run."""
    if docker is None:
        raise instance.InstanceError(
            'Pipelines run as Docker containers, but the docker command was '
            'not found on PATH. Install Docker and start it.'
        )
    probe = subprocess.run(
        [docker, 'version', '--format', '{{.Server.Version}}'],
        capture_output=True,
        text=True,
        check=False,
    )
    if probe.returncode != 0:
        detail = (probe.stderr or probe.stdout).strip().splitlines()
        raise instance.InstanceError(
            'Pipelines run as Docker containers, but the Docker daemon is not '
            'reachable. Start Docker and try again.'
            + (f' ({detail[-1]})' if detail else '')
        )


def allowed_origins(ui_port: Optional[int]) -> str:
    """Returns the pages that may call the API server from a browser.

    They are the UI's, under the two names a user opens it by, each as a
    browser sends it: without the port when that is 80. Any other page
    of this machine, such as a notebook server's, is refused: the API
    runs what it is sent as the local user. Without a UI there are none.
    """
    if ui_port is None:
        return ''
    port = '' if ui_port == 80 else f':{ui_port}'
    return ','.join(f'http://{host}{port}' for host in (LOOPBACK, 'localhost'))


def api_server_process(
    payload: payload_lib.Payload,
    data_dir: pathlib.Path,
    api_port: int,
    rpc_port: int,
    executor: str = DEFAULT_EXECUTOR,
    launch_id: str = '',
    ui_port: Optional[int] = None,
) -> supervisor.Process:
    environment = supervisor.base_environment()
    environment.update(
        {
            # Written by the server into the lock it holds, so that a later
            # launcher can tell a server of this launch from any other.
            instance.LAUNCH_ID_ENV: launch_id,
            'DBDRIVERNAME': 'sqlite',
            'DBCONFIG_SQLITECONFIG_PATH': str(data_dir / instance.DATABASE),
            'OBJECTSTORECONFIG_LOCALROOT': str(data_dir / instance.ARTIFACTS),
            # Where the server would stage its tasks anyway. It is set so
            # that a RUNTIME_STAGINGROOT of the user's shell does not move
            # them: instance.delete_data looks here, and nowhere else, for
            # tasks that may still be running.
            'RUNTIME_STAGINGROOT': str(data_dir / instance.STAGING),
            # The server executes the runs itself, which is also what it
            # does when nothing is set. A RUNTIME_WORKER=external of the
            # user's shell would leave that to a worker which nothing here
            # starts, and every run pending.
            'RUNTIME_WORKER': 'embedded',
            # The KFP runtime in place of Argo Workflows, which is what the
            # server executes runs on when nothing is set.
            'RUNTIME_ENGINE': 'kfp',
            'RUNTIME_EXECUTOR': executor,
            # Set also when it is empty, so that a list of the user's shell
            # does not let other pages in.
            'RUNTIME_ALLOWEDORIGINS': allowed_origins(ui_port),
            'POD_NAMESPACE': NAMESPACE,
            'MULTIUSER': 'false',
        }
    )
    if executor == SUBPROCESS:
        # Each task gets a virtual environment of the Python that runs this
        # command, which is the one the user's pipelines were written for.
        environment['RUNTIME_SUBPROCESS_PYTHON'] = sys.executable
    return supervisor.Process(
        name='API server',
        command=[
            str(payload.api_server),
            f'--config={payload.api_config}',
            '--sampleconfig=',
            f'--rpcPortFlag={LOOPBACK}:{rpc_port}',
            f'--httpPortFlag={LOOPBACK}:{api_port}',
            '-logtostderr=true',
        ],
        environment=environment,
        log_path=data_dir / instance.LOGS / 'apiserver.log',
        ready_url=f'http://{LOOPBACK}:{api_port}/apis/v2/healthz',
    )


def ui_process(
    payload: payload_lib.Payload,
    node: str,
    data_dir: pathlib.Path,
    api_port: int,
    ui_port: int,
) -> supervisor.Process:
    environment = supervisor.base_environment()
    environment.update(ui_environment(data_dir, api_port))
    return supervisor.Process(
        name='UI server',
        command=[
            node,
            str(payload.ui_server),
            str(payload.ui_static),
            str(ui_port),
        ],
        environment=environment,
        log_path=data_dir / instance.LOGS / 'ui.log',
        ready_url=f'http://{LOOPBACK}:{ui_port}/apis/v2/healthz',
    )


def ui_environment(data_dir: pathlib.Path, api_port: int) -> Dict[str, str]:
    """Configures the UI server for an installation without a cluster."""
    return {
        'ML_PIPELINE_SERVICE_HOST': LOOPBACK,
        'ML_PIPELINE_SERVICE_PORT': str(api_port),
        # Listen on this host only, like the API server.
        'FRONTEND_SERVER_LISTEN_HOST': LOOPBACK,
        # Artifacts are files under this directory; nothing else is served.
        'ARTIFACTS_LOCAL_ROOT': str(data_dir / instance.ARTIFACTS),
        # There is no cluster to ask about pods or a cloud project, and the
        # one that the kubeconfig of the user's shell selects is not this
        # installation's: the UI server reads no kubeconfig.
        'DISABLE_KUBERNETES': 'true',
        'DISABLE_GKE_METADATA': 'true',
        'STREAM_LOGS_FROM_SERVER_API': 'false',
        'NODE_ENV': 'production',
    }


def collect_garbage(api_endpoint: str) -> dict:
    """Asks the running server to release what finished runs still hold.

    Returns:
      The server's report: the runs settled, the runs that still hold
      something and why, and the number of attempts released.
    """
    request = urllib.request.Request(
        f'{api_endpoint}/apis/v2/runtime/garbage-collection',
        data=b'',
        method='POST',
    )
    try:
        with supervisor.open_local(request, timeout=300) as response:
            return json.loads(response.read())
    except urllib.error.HTTPError as error:
        detail = error.read().decode(errors='replace').strip()
        raise instance.InstanceError(
            f'The server refused to collect garbage: {detail or error}'
        ) from error
    except (urllib.error.URLError, OSError, ValueError) as error:
        raise instance.InstanceError(
            f'The server at {api_endpoint} did not answer: {error}'
        ) from error


def delete_data(
    data_dir: str,
    out: TextIO = sys.stdout,
    err: TextIO = sys.stderr,
) -> int:
    """Deletes the data of an installation that is not running.

    This is what "make -C local clean-data" runs. It is not a command of
    "kfp local", and needs nothing but the standard library, so that it
    also runs without the virtual environment.

    Returns:
      The process exit code.
    """
    try:
        if not data_dir:
            # Not the default one, which is where "kfp local" keeps the
            # user's own installation.
            raise instance.InstanceError(
                'No data directory was named, so none is deleted.'
            )
        resolved = instance.resolve_data_dir(data_dir)
        instance.delete_data(resolved)
    except instance.InstanceError as error:
        err.write(f'Error: {error}\n')
        return 1
    out.write(f'No runs, artifacts or logs are left in {resolved}.\n')
    return 0


def _open_browser(browser: Callable[[str], bool], url: str) -> None:
    """Opens the UI in a browser, and says so when that cannot be done."""
    try:
        opened = browser(url)
    except Exception:  # pylint: disable=broad-except
        opened = False
    if not opened:
        sys.stderr.write(
            f'Warning: could not open a browser; open {url} yourself.\n'
        )


def serve(
    options: Options,
    out: TextIO = sys.stdout,
    browser: Callable[[str], bool] = webbrowser.open,
) -> int:
    """Runs the installation in the foreground until interrupted.

    Returns:
      The process exit code.
    """
    payload = payload_lib.locate()
    data_dir = instance.resolve_data_dir(options.data_dir)
    # Before anything is made in it, the lock file included: a directory
    # that holds somebody else's files under the names an installation uses
    # is left exactly as it is.
    instance.claim(data_dir, mark=False)
    data_dir.mkdir(parents=True, exist_ok=True)
    # Held for as long as this launcher lives: no second one may look at
    # the directory, stop what it takes for orphans, or start servers over
    # the same database meanwhile.
    with instance.exclusive(data_dir) as held:
        # And for good now that no other launcher can be setting it up.
        instance.claim(data_dir)
        return _serve(options, payload, data_dir, held, out, browser)


def _serve(
    options: Options,
    payload: payload_lib.Payload,
    data_dir: pathlib.Path,
    held: IO[str],
    out: TextIO,
    browser: Callable[[str], bool],
) -> int:
    """Runs the installation over a data directory this launcher holds.

    Args:
      held: The file this launcher holds the data directory by.
    """
    running = instance.read_instance(data_dir)
    if running is not None:
        raise instance.InstanceError(
            f'A local installation is already running over {data_dir} '
            f'(process {running.pid}, API at {running.api_endpoint}). Stop '
            'it first, or use another --data-dir.'
        )
    node = payload_lib.find_node(payload) if options.with_ui else None
    if options.executor == DOCKER:
        check_docker(payload_lib.find_docker())

    # What a launcher that no longer runs left behind. Its record says which
    # launch that was. Its servers are those it recorded and those that
    # recorded themselves, which is every one of them that got to run: a
    # process it had started that was not that far yet held the directory,
    # and this launcher would not hold it now.
    left = instance.read_record(data_dir)
    stopped = instance.stop_orphans(data_dir)
    # And an API server that is known by its lock alone, as one that an
    # older "kfp local" started without getting to record it. Only a
    # server of that launch: anything else that executes pipelines over
    # this data was not started by "kfp local", and refuses the start.
    unrecorded = instance.stop_unrecorded_server(
        data_dir, left.launch_id if left is not None else ''
    )
    if unrecorded is not None:
        stopped.append(unrecorded)
    # Only now is nothing of that launch left. Had the record gone before
    # the server that was not recorded, a start that ended in between, by
    # Ctrl+C or because the server did not stop, would have left a server
    # that no later start could recognize as one of "kfp local".
    if left is not None:
        kept = instance.remove_instance(data_dir)
        if kept:
            # Its servers are stopped and its record is gone: these files
            # name nothing any more, and are in the way of nothing.
            sys.stderr.write(
                'Warning: could not remove what the servers of an earlier '
                '"kfp local" recorded of themselves. Nothing needs these '
                'files any more:\n' + ''.join(f'  {file}\n' for file in kept)
            )
    if stopped:
        out.write(
            f'Stopped {len(stopped)} server processes that an earlier '
            '"kfp local" left running.\n'
        )
    listeners = [
        ('API', options.api_port, DEFAULT_API_PORT),
        ('API (gRPC)', options.rpc_port, DEFAULT_RPC_PORT),
    ]
    if node is not None:
        listeners.append(('UI', options.ui_port, DEFAULT_UI_PORT))
    api_port, rpc_port, *ui_ports = choose_ports(listeners)
    api_endpoint = f'http://{LOOPBACK}:{api_port}'
    ui_endpoint = None
    if node is not None:
        ui_port = ui_ports[0]
        ui_endpoint = f'http://{LOOPBACK}:{ui_port}'

    # Recorded from the start, with each server as soon as it exists: if
    # this launcher is killed, the next one finds what it left running.
    record = instance.Instance(
        pid=os.getpid(),
        api_endpoint=api_endpoint,
        ui_endpoint=ui_endpoint,
        data_dir=str(data_dir),
        started=instance.process_start_time(os.getpid()),
        ready=False,
        launch_id=uuid.uuid4().hex,
        # Recorded before a server is started: where each of them records
        # itself, for a launcher that comes after this one from a shell
        # in which that is another place.
        records=str(instance.records_directory()),
    )

    def started(process: supervisor.Process) -> None:
        nonlocal record
        pid = process.handle.pid
        record = dataclasses.replace(
            record,
            servers=record.servers
            + [{'pid': pid, 'started': instance.process_start_time(pid)}],
        )
        instance.write_instance(data_dir, record)

    def recording(process: supervisor.Process, name: str) -> supervisor.Process:
        # This launcher can die between starting a server and recording it
        # above. The server's process records itself before it is the
        # server, holding the directory until it has; see
        # instance.recording.
        return dataclasses.replace(
            process,
            command=instance.recording(
                process.command,
                instance.server_record(
                    data_dir, name, pathlib.Path(record.records)
                ),
                record.launch_id,
            ),
            stdin=held,
        )

    processes = supervisor.Supervisor()
    processes.handle_signals()
    try:
        instance.write_instance(data_dir, record)
        out.write('Starting Kubeflow Pipelines...\n')
        out.flush()
        processes.start(
            recording(
                api_server_process(
                    payload,
                    data_dir,
                    api_port,
                    rpc_port,
                    options.executor,
                    record.launch_id,
                    ui_ports[0] if node is not None else None,
                ),
                instance.API_SERVER,
            ),
            on_started=started,
        )
        if node is not None:
            processes.start(
                recording(
                    ui_process(payload, node, data_dir, api_port, ui_port),
                    instance.UI_SERVER,
                ),
                on_started=started,
            )
        record = dataclasses.replace(record, ready=True)
        instance.write_instance(data_dir, record)

        if ui_endpoint:
            out.write(f'KFP UI:  {ui_endpoint}\n')
        out.write(f'KFP API: {api_endpoint}\n')
        out.write(f'Data and logs: {data_dir}\n')
        out.write("To use the SDK: kfp.Client(host='local')\n")
        out.write('Press Ctrl+C to stop.\n')
        out.flush()
        if ui_endpoint and options.open_browser:
            # Beside the watch over the servers, not before it. A browser
            # that runs in the foreground keeps the call that opens it
            # until it is closed, and the servers have to be stopped on a
            # signal, or when one of them exits, meanwhile. The thread does
            # not keep the launcher from ending while such a browser is
            # open.
            threading.Thread(
                target=_open_browser,
                args=(browser, ui_endpoint),
                name='browser',
                daemon=True,
            ).start()

        def stopping() -> None:
            out.write('\nStopping...\n')
            out.flush()

        return processes.wait(on_stopping=stopping)
    except supervisor.Interrupted:
        # Asked to stop while the servers were still starting.
        out.write('\nStopping...\n')
        out.flush()
        return 0
    finally:
        processes.stop()
        instance.remove_instance(data_dir)
        processes.restore_signals()
