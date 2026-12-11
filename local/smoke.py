#!/usr/bin/env python3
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
"""Runs a pipeline on kfp-local as a user gets it: installed from its wheel.

The launcher's own tests start stand-in servers, and the runtime's tests
start the API server without the launcher. Nothing else starts all three
real parts together, from what is published: the launcher, the API server
and the UI server it starts.

This builds the wheel, installs it with the SDK of this checkout into a new
virtual environment, starts "kfp local ui", runs a pipeline of lightweight
Python components with the subprocess executor from a client that is given
host='local', reads the run back through the UI server, and stops the
installation. It needs Go, the Node.js version of frontend/.nvmrc and
Python, and neither Docker nor Kubernetes.

  python3 local/smoke.py
"""

import argparse
import json
import os
import pathlib
import signal
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request
from typing import Dict, List, Optional

ROOT = pathlib.Path(__file__).resolve().parent.parent
PIPELINE = (
    ROOT
    / 'backend'
    / 'test'
    / 'kfp_runtime'
    / 'testdata'
    / 'python_artifacts.yaml'
)

# Starting means migrating a new database and starting two servers.
START_TIMEOUT = 180
# Each component installs its packages into a new virtual environment.
RUN_TIMEOUT = 900
STOP_TIMEOUT = 60

_SUBMIT = """
import json, os, sys
from kfp import client

# The installation that is running, wherever its launcher put it.
c = client.Client(host='local')
run = c.create_run_from_pipeline_package(
    os.environ['PIPELINE'], arguments=json.loads(os.environ['ARGUMENTS'])
)
done = c.wait_for_run_completion(run.run_id, timeout=int(os.environ['TIMEOUT']))
print(json.dumps({'run_id': run.run_id, 'state': done.state}))
"""


class Failure(Exception):
    """What went wrong, for the last line of the output."""


def step(message: str) -> None:
    print(f'==> {message}', flush=True)


def run(command: List[str], **kwargs) -> subprocess.CompletedProcess:
    print('+ ' + ' '.join(str(part) for part in command), flush=True)
    return subprocess.run(command, check=True, **kwargs)


def fetch(url: str, origin: Optional[str] = None) -> 'tuple[int, str]':
    """Returns the status and body of a GET, also for an error status.

    With an origin, it is sent as a browser does for a page of that
    origin.
    """
    request = urllib.request.Request(
        url, headers={'Origin': origin} if origin else {}
    )
    try:
        with urllib.request.urlopen(request, timeout=30) as response:
            return response.status, response.read().decode('utf-8', 'replace')
    except urllib.error.HTTPError as error:
        return error.code, error.read().decode('utf-8', 'replace')


def build_wheel(output: pathlib.Path, skip_npm_install: bool) -> pathlib.Path:
    command = [
        sys.executable,
        str(ROOT / 'local' / 'build.py'),
        '--output-dir',
        str(output),
    ]
    if skip_npm_install:
        command.append('--skip-npm-install')
    run(command, cwd=ROOT)
    wheels = sorted(output.glob('kfp_local-*.whl'))
    if len(wheels) != 1:
        raise Failure(
            f'expected one kfp-local wheel in {output}, found {wheels}'
        )
    return wheels[0]


def install(wheel: pathlib.Path, venv: pathlib.Path) -> pathlib.Path:
    """Installs the wheel and this checkout's SDK, and returns the venv's
    bin."""
    run([sys.executable, '-m', 'venv', str(venv)])
    bin_dir = venv / 'bin'
    # Together, so that the wheel's exact pin on the SDK is met by this
    # checkout's SDK and not looked for on PyPI.
    run(
        [
            str(bin_dir / 'python'),
            '-m',
            'pip',
            'install',
            '--quiet',
            str(wheel),
            str(ROOT / 'sdk' / 'python'),
        ]
    )
    return bin_dir


def endpoints(
    kfp: pathlib.Path, data_dir: pathlib.Path
) -> Optional[Dict[str, str]]:
    """Returns what "kfp local env" exports, or None while nothing runs."""
    result = subprocess.run(
        [str(kfp), 'local', 'env', '--data-dir', str(data_dir)],
        capture_output=True,
        text=True,
    )
    if result.returncode != 0:
        return None
    exported = {}
    for line in result.stdout.splitlines():
        if line.startswith('export ') and '=' in line:
            name, value = line[len('export ') :].split('=', 1)
            exported[name] = value.strip('\'"')
    return exported


def wait_until_started(
    launcher: subprocess.Popen, kfp: pathlib.Path, data_dir: pathlib.Path
) -> Dict[str, str]:
    deadline = time.monotonic() + START_TIMEOUT
    while time.monotonic() < deadline:
        if launcher.poll() is not None:
            raise Failure(
                f'"kfp local ui" exited with code {launcher.returncode} while starting'
            )
        exported = endpoints(kfp, data_dir)
        if exported and exported.get('KF_PIPELINES_UI_ENDPOINT'):
            return exported
        time.sleep(1)
    raise Failure(
        f'"kfp local ui" was not ready within {START_TIMEOUT} seconds'
    )


def check(condition: bool, message: str) -> None:
    if not condition:
        raise Failure(message)


def exercise(
    bin_dir: pathlib.Path, data_dir: pathlib.Path, log: pathlib.Path
) -> None:
    kfp = bin_dir / 'kfp'
    environment = dict(os.environ)
    # A kubeconfig that cannot be read: the UI of a local installation reads
    # none, and asks no cluster for anything.
    environment['KUBECONFIG'] = str(data_dir.parent / 'no-such-kubeconfig')
    # The installations this user has running are listed here. One of its own
    # keeps the list to this installation, which the SDK then finds as
    # "local" whatever else runs on the machine.
    environment['XDG_STATE_HOME'] = str(data_dir.parent / 'state')
    # Nor is the SDK to be pointed anywhere by the shell this runs from.
    environment.pop('KF_PIPELINES_ENDPOINT', None)
    environment.pop('KF_PIPELINES_UI_ENDPOINT', None)
    step('Starting "kfp local ui" with the subprocess executor')
    with open(log, 'w') as output:
        launcher = subprocess.Popen(
            [
                str(kfp),
                'local',
                'ui',
                '--no-browser',
                '--executor',
                'subprocess',
                '--data-dir',
                str(data_dir),
            ],
            stdout=output,
            stderr=subprocess.STDOUT,
            env=environment,
            start_new_session=True,
        )
    try:
        exported = wait_until_started(launcher, kfp, data_dir)
        api, ui = (
            exported['KF_PIPELINES_ENDPOINT'],
            exported['KF_PIPELINES_UI_ENDPOINT'],
        )
        print(f'API server at {api}, UI at {ui}', flush=True)

        step('Reading the UI')
        status, body = fetch(ui + '/')
        check(
            status == 200 and '<div id="root"' in body,
            f'GET {ui}/ returned {status} without the application',
        )
        status, body = fetch(ui + '/apis/v2beta1/healthz')
        check(
            status == 200,
            f'the UI server does not reach the API server: GET /apis/v2beta1/healthz returned {status}: {body[:300]}',
        )
        status, body = fetch(ui + '/k8s/pod?podname=pod&podnamespace=kubeflow')
        check(
            status == 501 and 'needs a Kubernetes cluster' in body,
            f'the UI server answered a question about a pod with {status}: {body[:300]}',
        )

        step('Calling the API as pages do')
        # The UI's own pages reach the API through the UI server, which
        # passes the origin of the page on for the API server to decide.
        # Asked of a route that is proxied: the UI server answers the
        # health route itself, whatever the API server makes of the page.
        status, body = fetch(ui + '/apis/v2beta1/experiments', origin=ui)
        check(
            status == 200 and 'experiments' in body,
            f'a page of the UI was refused its own API: {status}: {body[:300]}',
        )
        # A page of another application on this machine reaches neither
        # server: the API runs what it is sent as the local user.
        elsewhere = 'http://127.0.0.1:1'
        for name, address in (('UI server', ui), ('API server', api)):
            status, body = fetch(
                address + '/apis/v2beta1/healthz', origin=elsewhere
            )
            check(
                status == 403,
                f'the {name} answered a page of {elsewhere} with {status}: {body[:300]}',
            )

        step('Running a pipeline through the SDK')
        submitted = subprocess.run(
            [str(bin_dir / 'python'), '-W', 'ignore', '-c', _SUBMIT],
            env=dict(
                environment,
                PIPELINE=str(PIPELINE),
                ARGUMENTS='{}',
                TIMEOUT=str(RUN_TIMEOUT),
            ),
            capture_output=True,
            text=True,
        )
        check(
            submitted.returncode == 0,
            f'the run could not be submitted or waited for:\n{submitted.stdout}\n{submitted.stderr}',
        )
        outcome = json.loads(submitted.stdout.strip().splitlines()[-1])
        print(f'Run {outcome["run_id"]} ended {outcome["state"]}', flush=True)

        step('Reading the run back through the UI server')
        status, body = fetch(f'{ui}/apis/v2beta1/runs/{outcome["run_id"]}')
        check(
            status == 200,
            f'GET /apis/v2beta1/runs/{outcome["run_id"]} through the UI returned {status}: {body[:300]}',
        )
        recorded = json.loads(body)
        check(
            recorded.get('state') == 'SUCCEEDED',
            f'the run ended {recorded.get("state")}: {json.dumps(recorded.get("error"))}',
        )
        check(
            outcome['state'] == 'SUCCEEDED',
            f'the SDK saw the run end {outcome["state"]}',
        )

        step('Stopping the installation')
        os.killpg(launcher.pid, signal.SIGINT)
        try:
            code = launcher.wait(timeout=STOP_TIMEOUT)
        except subprocess.TimeoutExpired:
            raise Failure(
                f'"kfp local ui" did not stop within {STOP_TIMEOUT} seconds of Ctrl+C'
            )
        check(code == 0, f'"kfp local ui" exited with code {code} after Ctrl+C')
        check(
            endpoints(kfp, data_dir) is None,
            'the installation is still listed as running after it stopped',
        )
        for name, address in (
            ('API server', api + '/apis/v2beta1/healthz'),
            ('UI server', ui + '/'),
        ):
            try:
                fetch(address)
            except (urllib.error.URLError, OSError):
                continue
            raise Failure(
                f'the {name} still answers at {address} after the launcher stopped'
            )
    finally:
        if launcher.poll() is None:
            os.killpg(launcher.pid, signal.SIGTERM)
            try:
                launcher.wait(timeout=STOP_TIMEOUT)
            except subprocess.TimeoutExpired:
                os.killpg(launcher.pid, signal.SIGKILL)


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__.split('\n')[0])
    parser.add_argument(
        '--wheel',
        type=pathlib.Path,
        help='A kfp-local wheel to test. Built from the checkout when not given.',
    )
    parser.add_argument(
        '--skip-npm-install',
        action='store_true',
        help='Build with frontend/node_modules as it is instead of running "npm ci".',
    )
    args = parser.parse_args()

    with tempfile.TemporaryDirectory(prefix='kfp-local-smoke-') as scratch:
        work = pathlib.Path(os.path.realpath(scratch))
        log = work / 'launcher.log'
        try:
            wheel = args.wheel
            if wheel is None:
                step('Building the wheel')
                wheel = build_wheel(work / 'dist', args.skip_npm_install)
            step(f'Installing {wheel.name} and the SDK of this checkout')
            bin_dir = install(wheel.resolve(), work / 'venv')
            exercise(bin_dir, work / 'data', log)
        except (Failure, subprocess.CalledProcessError) as failure:
            if log.exists():
                print("---- the end of the launcher's output ----", flush=True)
                print(
                    '\n'.join(
                        log.read_text(errors='replace').splitlines()[-80:]
                    ),
                    flush=True,
                )
            print(f'FAILED: {failure}', file=sys.stderr, flush=True)
            return 1
    print(
        'PASSED: kfp-local, installed from its wheel, ran a pipeline and stopped.',
        flush=True,
    )
    return 0


if __name__ == '__main__':
    sys.exit(main())
