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
"""Runs a pipeline on kfp-local, installed from its wheel.

The other tests here use stand-in servers. This one runs the real
launcher, API server and UI together, with the subprocess executor. It
is only selected by ``-m e2e``, and tests the wheel that KFP_LOCAL_WHEEL
names. ``make -C local test-e2e-wheel`` builds the wheel and runs it.
"""

import json
import os
import pathlib
import signal
import subprocess
import sys
import time
import urllib.error
import urllib.request
from typing import Dict, Iterator, List, Optional, Tuple

import pytest

_ROOT = pathlib.Path(__file__).resolve().parents[2]
_PIPELINE = _ROOT / 'backend/test/kfp_runtime/testdata/python_artifacts.yaml'

# Starting means migrating a new database and starting two servers.
_START_TIMEOUT = 180
# Each component installs its packages into a new virtual environment.
_RUN_TIMEOUT = 900
_STOP_TIMEOUT = 60

_SUBMIT = """
import json, sys
from kfp import client

c = client.Client(host='local')
run = c.create_run_from_pipeline_package(sys.argv[1], arguments={})
done = c.wait_for_run_completion(run.run_id, timeout=int(sys.argv[2]))
print(json.dumps({'run_id': run.run_id, 'state': done.state}))
"""


@pytest.fixture
def bin_dir(tmp_path: pathlib.Path) -> pathlib.Path:
    """The environment's bin, with the wheel and this checkout's SDK."""
    wheel = os.environ.get('KFP_LOCAL_WHEEL')
    if not wheel or not pathlib.Path(wheel).is_file():
        pytest.fail(f'KFP_LOCAL_WHEEL does not name a wheel: {wheel!r}')
    venv = tmp_path / 'venv'
    subprocess.run([sys.executable, '-m', 'venv', str(venv)], check=True)
    # Install together, so that the exact SDK pin is met by this checkout.
    subprocess.run(
        [
            str(venv / 'bin' / 'python'),
            *('-m', 'pip', 'install', '--quiet'),
            str(pathlib.Path(wheel).resolve()),
            str(_ROOT / 'sdk' / 'python'),
        ],
        check=True,
    )
    return venv / 'bin'


@pytest.fixture
def launcher(
    bin_dir: pathlib.Path,
    tmp_path: pathlib.Path,
    monkeypatch: pytest.MonkeyPatch,
) -> Iterator[subprocess.Popen]:
    """A running "kfp local ui" over tmp_path / 'data'."""
    # A local installation must not read a kubeconfig.
    monkeypatch.setenv('KUBECONFIG', str(tmp_path / 'no-such-kubeconfig'))
    monkeypatch.delenv('KF_PIPELINES_ENDPOINT', raising=False)
    monkeypatch.delenv('KF_PIPELINES_UI_ENDPOINT', raising=False)
    # The wheel's own servers are under test.
    monkeypatch.delenv('KFP_LOCAL_PAYLOAD_DIR', raising=False)
    log = tmp_path / 'launcher.log'
    with open(log, 'w') as output:
        process = subprocess.Popen(
            [
                str(bin_dir / 'kfp'),
                *('local', 'ui', '--no-browser', '--executor', 'subprocess'),
                *('--data-dir', str(tmp_path / 'data')),
            ],
            stdout=output,
            stderr=subprocess.STDOUT,
            start_new_session=True,
        )
    try:
        yield process
    finally:
        if process.poll() is None:
            os.killpg(process.pid, signal.SIGTERM)
            try:
                process.wait(timeout=_STOP_TIMEOUT)
            except subprocess.TimeoutExpired:
                os.killpg(process.pid, signal.SIGKILL)
        # pytest shows this if the test failed.
        print(log.read_text(errors='replace'))


@pytest.mark.e2e
def test_the_installed_wheel_runs_a_pipeline(
    launcher: subprocess.Popen, bin_dir: pathlib.Path, tmp_path: pathlib.Path
) -> None:
    env = [
        str(bin_dir / 'kfp'),
        *('local', 'env', '--data-dir', str(tmp_path / 'data')),
    ]
    exported = _wait_until_started(launcher, env)
    api = exported['KF_PIPELINES_ENDPOINT']
    ui = exported['KF_PIPELINES_UI_ENDPOINT']

    status, body = _fetch(ui + '/')
    assert status == 200 and '<div id="root"' in body, body[:300]
    status, body = _fetch(ui + '/apis/v2beta1/healthz')
    assert status == 200, body
    status, body = _fetch(ui + '/k8s/pod?podname=pod&podnamespace=kubeflow')
    assert status == 501 and 'needs a Kubernetes cluster' in body, body

    # The UI server forwards the page's origin. Use a proxied route: it answers
    # the health route itself.
    status, body = _fetch(ui + '/apis/v2beta1/experiments', origin=ui)
    assert status == 200 and 'experiments' in body, body
    # Another local application's page must be refused by both servers.
    for address in (ui, api):
        status, body = _fetch(
            address + '/apis/v2beta1/healthz', origin='http://127.0.0.1:1'
        )
        assert status == 403, f'{address}: {body}'

    submitted = subprocess.run(
        [
            str(bin_dir / 'python'),
            *('-W', 'ignore', '-c', _SUBMIT),
            *(str(_PIPELINE), str(_RUN_TIMEOUT)),
        ],
        capture_output=True,
        text=True,
    )
    assert submitted.returncode == 0, submitted.stdout + submitted.stderr
    outcome = json.loads(submitted.stdout.strip().splitlines()[-1])
    status, body = _fetch(f'{ui}/apis/v2beta1/runs/{outcome["run_id"]}')
    assert status == 200, body
    assert json.loads(body)['state'] == 'SUCCEEDED', body
    assert outcome['state'] == 'SUCCEEDED'

    os.killpg(launcher.pid, signal.SIGINT)
    assert launcher.wait(timeout=_STOP_TIMEOUT) == 0
    assert _exports(env) is None
    for address in (api + '/apis/v2beta1/healthz', ui + '/'):
        with pytest.raises(OSError):
            _fetch(address)


def _fetch(url: str, origin: Optional[str] = None) -> Tuple[int, str]:
    """Returns the status and body of a GET, as a page of origin if given."""
    request = urllib.request.Request(
        url, headers={'Origin': origin} if origin else {}
    )
    try:
        with urllib.request.urlopen(request, timeout=30) as response:
            return response.status, response.read().decode('utf-8', 'replace')
    except urllib.error.HTTPError as error:
        return error.code, error.read().decode('utf-8', 'replace')


def _exports(env: List[str]) -> Optional[Dict[str, str]]:
    """Returns what "kfp local env" exports, or None while nothing runs."""
    result = subprocess.run(env, capture_output=True, text=True)
    if result.returncode != 0:
        return None
    exported = {}
    for line in result.stdout.splitlines():
        if line.startswith('export ') and '=' in line:
            name, value = line[len('export ') :].split('=', 1)
            exported[name] = value.strip('\'"')
    return exported


def _wait_until_started(
    launcher: subprocess.Popen, env: List[str]
) -> Dict[str, str]:
    deadline = time.monotonic() + _START_TIMEOUT
    while time.monotonic() < deadline:
        assert launcher.poll() is None, '"kfp local ui" exited while starting'
        exported = _exports(env)
        if exported and exported.get('KF_PIPELINES_UI_ENDPOINT'):
            return exported
        time.sleep(1)
    pytest.fail(f'"kfp local ui" was not ready in {_START_TIMEOUT} seconds')
