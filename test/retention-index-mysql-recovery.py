#!/usr/bin/env python3
# Copyright 2026 The Kubeflow Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
"""Exercise retention-index cancellation and crash recovery on disposable
MySQL.

Requires Docker and Go. Never accepts an existing container or database
endpoint. The crash uses SIGKILL and restarts the same container with
its original data.
"""

import argparse
import os
import signal
import socket
import subprocess
import tempfile
import time
import uuid
from contextlib import suppress
from pathlib import Path
from types import FrameType

SHUTDOWN_SIGNALS = (signal.SIGTERM, signal.SIGHUP)


def exit_on_signal(signum: int, _frame: FrameType | None) -> None:
    raise SystemExit(128 + signum)


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--image', default='mysql:8.0')
    args = parser.parse_args()
    name = 'kfp-retention-recovery-' + uuid.uuid4().hex[:12]
    password = uuid.uuid4().hex
    repo = Path(__file__).resolve().parents[1]
    process = None
    container_id = None

    def docker(*arguments: str) -> str:
        return subprocess.check_output(
            ['docker', *arguments], text=True
        ).strip()

    try:
        # Docker can reassign an ephemeral published port on restart. Reserve a
        # concrete port so the application's DSN remains stable across the crash.
        with socket.socket() as listener:
            listener.bind(('127.0.0.1', 0))
            port = str(listener.getsockname()[1])
        container_id = docker(
            'create',
            '--name',
            name,
            '-p',
            f'127.0.0.1:{port}:3306',
            '-e',
            'MYSQL_ROOT_PASSWORD=' + password,
            args.image,
            '--performance-schema=ON',
            '--innodb-buffer-pool-size=134217728',
        )
        docker('start', container_id)
        port = docker(
            'inspect',
            '--format',
            '{{(index (index .NetworkSettings.Ports "3306/tcp") 0).HostPort}}',
            name,
        )
        deadline = time.monotonic() + 120
        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise RuntimeError('Disposable MySQL did not become ready')
            try:
                ready = subprocess.run(
                    [
                        'docker',
                        'exec',
                        '-e',
                        'MYSQL_PWD=' + password,
                        name,
                        'mysql',
                        '--protocol=TCP',
                        '-h127.0.0.1',
                        '-uroot',
                        '-e',
                        'SELECT 1',
                    ],
                    timeout=remaining,
                    stdout=subprocess.DEVNULL,
                    stderr=subprocess.DEVNULL,
                )
            except subprocess.TimeoutExpired as exc:
                raise RuntimeError(
                    'Disposable MySQL did not become ready'
                ) from exc
            if ready.returncode == 0:
                break
            time.sleep(1)
        docker(
            'exec',
            '-e',
            'MYSQL_PWD=' + password,
            name,
            'mysql',
            '--protocol=TCP',
            '-h127.0.0.1',
            '-uroot',
            '-e',
            "UPDATE performance_schema.setup_instruments SET ENABLED='YES', TIMED='YES' WHERE NAME LIKE 'stage/innodb/alter%'; UPDATE performance_schema.setup_consumers SET ENABLED='YES' WHERE NAME LIKE 'events_stages%'; SELECT VERSION();",
        )
        env = os.environ.copy()
        env['KFP_RECURRING_MYSQL_TEST_DSN'] = (
            f'root:{password}@tcp(127.0.0.1:{port})/mysql?parseTime=true&timeout=2s'
        )
        env['KFP_RETENTION_MYSQL_INTERRUPTION_TEST'] = 'true'
        command = [
            'go',
            'test',
            './backend/src/apiserver/client_manager',
            '-count=1',
            '-v',
            '-timeout=10m',
            '-run',
        ]
        subprocess.run(
            command + ['^TestRetentionIndexesMySQLInterruptedBuild$'],
            cwd=repo,
            env=env,
            check=True,
        )
        with tempfile.TemporaryDirectory(prefix='kfp-retention-crash-') as tmp:
            marker = Path(tmp) / 'ready'
            env['KFP_RETENTION_MYSQL_CRASH_READY_FILE'] = str(marker)
            process = subprocess.Popen(
                command + ['^TestRetentionIndexesMySQLCrashRecovery$'],
                cwd=repo,
                env=env,
                start_new_session=True,
            )
            deadline = time.monotonic() + 300
            while not marker.exists():
                if process.poll() is not None:
                    raise RuntimeError(
                        'Crash test exited before active-build signal'
                    )
                if time.monotonic() >= deadline:
                    raise RuntimeError(
                        'Timed out waiting for active index build'
                    )
                time.sleep(0.01)
            print(
                'Crashing disposable MySQL after measured build progress',
                flush=True,
            )
            docker('kill', '--signal=KILL', name)
            docker('start', name)
            restarted_port = docker(
                'inspect',
                '--format',
                '{{(index (index .NetworkSettings.Ports "3306/tcp") 0).HostPort}}',
                name,
            )
            if restarted_port != port:
                raise RuntimeError(
                    'Disposable database endpoint changed on restart'
                )
            if process.wait(timeout=300) != 0:
                raise RuntimeError('Crash recovery test failed')
            process = None
    finally:
        # A second shutdown request must not interrupt group or database cleanup.
        for signum in SHUTDOWN_SIGNALS:
            signal.signal(signum, signal.SIG_IGN)
        if process is not None:
            # The go test driver can exit before its binary. The isolated
            # process group still has the driver's PID as its group ID.
            with suppress(ProcessLookupError):
                os.killpg(process.pid, signal.SIGTERM)
            with suppress(subprocess.TimeoutExpired):
                process.wait(timeout=10)
            with suppress(ProcessLookupError):
                os.killpg(process.pid, signal.SIGKILL)
            process.wait()
        if container_id:
            subprocess.run(
                ['docker', 'logs', '--tail', '35', container_id], check=False
            )
            subprocess.run(['docker', 'rm', '-fv', container_id], check=False)


if __name__ == '__main__':
    # The isolated process group no longer receives the harness's signals.
    previous = {
        sig: signal.signal(sig, exit_on_signal) for sig in SHUTDOWN_SIGNALS
    }
    try:
        main()
    finally:
        for sig, handler in previous.items():
            signal.signal(sig, handler)
