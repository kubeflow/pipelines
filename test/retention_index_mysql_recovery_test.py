# Copyright 2026 The Kubeflow Authors
# SPDX-License-Identifier: Apache-2.0
"""Check the crash harness's process cleanup without a database."""

import contextlib
import os
import runpy
import signal
import subprocess
import sys
import unittest
from pathlib import Path
from unittest import mock

HARNESS = Path(__file__).with_name('retention-index-mysql-recovery.py')


@unittest.skipUnless(os.name == 'posix', 'requires process groups')
class CrashCleanupTest(unittest.TestCase):
    def test_stops_child_before_database_removal(self) -> None:
        for exited in (False, True):
            with self.subTest(parent_exited=exited):
                self.check_cleanup(exited)

    def test_stops_child_on_shutdown(self) -> None:
        for signum in (signal.SIGTERM, signal.SIGHUP):
            with self.subTest(signum=signum):
                previous = signal.getsignal(signum)
                self.check_cleanup(False, signum)
                self.assertEqual(signal.getsignal(signum), previous)

    def check_cleanup(
        self, exited: bool, signum: signal.Signals | None = None
    ) -> None:
        # Model the go driver and its test binary. The child ignores TERM and
        # holds stdout open until it exits, even if the driver has exited.
        child = (
            'import os, signal, time; '
            'signal.signal(signal.SIGTERM, signal.SIG_IGN); '
            'print(os.getpid(), flush=True); time.sleep(60)'
        )
        parent = (
            'import subprocess, sys, time; '
            f'subprocess.Popen([sys.executable, "-c", {child!r}]); '
            + ('sys.exit(1)' if exited else 'time.sleep(15)')
        )
        driver: subprocess.Popen[str] | None = None
        child_pid: int | None = None
        removed = False

        def launch(
            command: list[str],
            *,
            cwd: Path,
            env: dict[str, str],
            start_new_session: bool = False,
        ) -> subprocess.Popen[str]:
            nonlocal driver, child_pid
            driver = subprocess.Popen(
                [sys.executable, '-c', parent],
                stdout=subprocess.PIPE,
                text=True,
                cwd=cwd,
                env=env,
                start_new_session=start_new_session,
            )
            assert driver.stdout is not None
            child_pid = int(driver.stdout.readline())
            if exited:
                driver.wait(timeout=5)
            else:
                Path(env['KFP_RETENTION_MYSQL_CRASH_READY_FILE']).touch()
            return driver

        def docker(command: list[str], **kwargs: object) -> str:
            if command[1] == 'kill':
                if signum is not None:
                    # Don't send a fatal signal to an unprotected test runner.
                    if not callable(signal.getsignal(signum)):
                        self.fail('harness did not register a shutdown handler')
                    signal.raise_signal(signum)
                raise RuntimeError('simulated crash failure')
            return 'fixture'

        def run(
            command: list[str], **kwargs: object
        ) -> subprocess.CompletedProcess[bytes]:
            nonlocal removed
            if command[:2] == ['docker', 'logs'] and signum is not None:
                # A repeated shutdown request must not prevent removal.
                self.assertEqual(signal.getsignal(signum), signal.SIG_IGN)
                signal.raise_signal(signum)
            if command[:2] == ['docker', 'rm']:
                assert driver is not None
                removed = True
                try:
                    driver.communicate(timeout=1)
                except subprocess.TimeoutExpired:
                    self.fail('test binary still running at database removal')
            return subprocess.CompletedProcess(command, 0)

        commands = mock.Mock(wraps=subprocess)
        commands.TimeoutExpired = subprocess.TimeoutExpired
        commands.Popen.side_effect = launch
        commands.check_output.side_effect = docker
        commands.run.side_effect = run
        try:
            with (
                mock.patch.dict(sys.modules, {'subprocess': commands}),
                mock.patch.object(sys, 'argv', [str(HARNESS)]),
                self.assertRaisesRegex(SystemExit, f'^{128 + signum}$')
                if signum is not None
                else self.assertRaisesRegex(
                    RuntimeError, 'exited before|simulated crash'
                ),
            ):
                runpy.run_path(str(HARNESS), run_name='__main__')
            self.assertTrue(removed)
        finally:
            if driver is not None:
                if driver.poll() is None:
                    driver.kill()
                assert driver.stdout is not None
                if child_pid and not driver.stdout.closed:
                    with contextlib.suppress(ProcessLookupError):
                        os.kill(child_pid, signal.SIGKILL)
                driver.communicate(timeout=5)
