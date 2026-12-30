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

# Tasks run in containers, or as local Python processes.
DOCKER = 'docker'
SUBPROCESS = 'subprocess'
EXECUTORS = (DOCKER, SUBPROCESS)
DEFAULT_EXECUTOR = DOCKER

# Recorded on runs. The API server requires a value.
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
    taken: Sequence[int] = (),
) -> List[int]:
    """Returns a distinct port for each listener, in order.

    listeners holds names, requested ports and defaults. A requested
    port must be free; a default is replaced if it is in use or in
    taken. Raises InstanceError if a requested port is in use or
    repeated.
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
                default, taken=[*chosen.values(), *taken]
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
    """Returns the UI's origins, which may call the API server from a browser.

    Port 80 is omitted, as browsers do. Other pages are refused, because
    the API is unauthenticated.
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
            # Identifies this launch in the server's lock.
            instance.LAUNCH_ID_ENV: launch_id,
            'DBDRIVERNAME': 'sqlite',
            'DBCONFIG_SQLITECONFIG_PATH': str(data_dir / instance.DATABASE),
            'OBJECTSTORECONFIG_LOCALROOT': str(data_dir / instance.ARTIFACTS),
            # Set explicitly, to override the user's shell: instance.delete_data
            # looks for running tasks only here.
            'RUNTIME_STAGINGROOT': str(data_dir / instance.STAGING),
            # Set explicitly: "external" in the user's shell would leave every
            # run pending.
            'RUNTIME_WORKER': 'embedded',
            # The default is Argo Workflows.
            'RUNTIME_ENGINE': 'kfp',
            'RUNTIME_EXECUTOR': executor,
            # Set even if empty, to override the user's shell.
            'RUNTIME_ALLOWEDORIGINS': allowed_origins(ui_port),
            'POD_NAMESPACE': NAMESPACE,
            'MULTIUSER': 'false',
        }
    )
    if executor == SUBPROCESS:
        # Tasks use the Python that runs this command.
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
        # Ignore any cluster in the user's kubeconfig.
        'DISABLE_KUBERNETES': 'true',
        'DISABLE_GKE_METADATA': 'true',
        'STREAM_LOGS_FROM_SERVER_API': 'false',
        'NODE_ENV': 'production',
    }


def collect_garbage(api_endpoint: str) -> dict:
    """Asks the server to release what finished runs still hold.

    Returns its report.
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
    """Deletes a stopped installation's data, and returns the exit code.

    Used by "make -C local clean-data". It needs only the standard
    library, so it also runs without the virtual environment.
    """
    try:
        if not data_dir:
            # The default is the user's own installation.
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
    """Runs the installation until interrupted, and returns the exit code."""
    payload = payload_lib.locate()
    data_dir = instance.resolve_data_dir(options.data_dir)
    # Check before creating anything, so that a refused directory is unchanged.
    instance.claim(data_dir, mark=False)
    data_dir.mkdir(parents=True, exist_ok=True)
    # Held for this launcher's lifetime, to exclude others.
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
    """Runs the installation.

    held is the locked file of the data directory.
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

    # Stop servers left by an earlier launcher. Every one that ran is recorded:
    # until then it would still hold the directory lock.
    left = instance.read_record(data_dir)
    stopped = instance.stop_orphans(data_dir)
    # An older "kfp local" may have left an API server known only by its lock.
    # Servers of other origins refuse the start.
    unrecorded = instance.stop_unrecorded_server(
        data_dir, left.launch_id if left is not None else ''
    )
    if unrecorded is not None:
        stopped.append(unrecorded)
    # Remove the record last: if interrupted earlier, the next start still needs
    # it.
    if left is not None:
        kept = instance.remove_instance(data_dir)
        if kept:
            # The servers are gone, so leftover records are harmless.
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
    with instance.picking_ports() as taken:
        ports = choose_ports(listeners, taken)
        api_port, rpc_port, *ui_ports = ports
        api_endpoint = f'http://{LOOPBACK}:{api_port}'
        ui_endpoint = None
        if node is not None:
            ui_port = ui_ports[0]
            ui_endpoint = f'http://{LOOPBACK}:{ui_port}'
        # Recorded early, so that the next launcher finds the servers if this
        # one is killed.
        record = instance.Instance(
            pid=os.getpid(),
            api_endpoint=api_endpoint,
            ui_endpoint=ui_endpoint,
            data_dir=str(data_dir),
            started=instance.process_start_time(os.getpid()),
            ready=False,
            launch_id=uuid.uuid4().hex,
            # The next launcher may have another environment.
            records=str(instance.records_directory()),
            ports=ports,
        )
        instance.write_instance(data_dir, record)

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
        # The launcher may die before recording a server, so servers record
        # themselves; see instance.recording.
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
            # On a thread, because a foreground browser blocks until closed, and
            # the servers must be watched meanwhile. It does not keep the
            # launcher alive.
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
