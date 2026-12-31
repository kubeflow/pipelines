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
"""Starts, watches and stops the processes of a local installation."""

import dataclasses
import os
import pathlib
import signal
import subprocess
import time
import urllib.error
import urllib.request
from typing import IO, Any, Callable, Dict, List, Optional

from kfp_local import instance

# How long a process may take to become ready.
READY_TIMEOUT_SECONDS = 120.0
STOP_TIMEOUT_SECONDS = instance.STOP_TIMEOUT_SECONDS
# How much of the end of a log is read to show its last lines.
_LOG_TAIL_BYTES = 64 * 1024

# The servers are local, so bypass any proxy.
_DIRECT = urllib.request.build_opener(urllib.request.ProxyHandler({}))


def open_local(request: Any, timeout: float) -> Any:
    """Opens a local server's URL, like ``urllib.request.urlopen``."""
    return _DIRECT.open(request, timeout=timeout)


class Interrupted(Exception):
    """A signal asked the launcher to stop before its servers were ready."""


@dataclasses.dataclass
class Process:
    """One child process and the file its output goes to."""

    name: str
    command: List[str]
    environment: Dict[str, str]
    log_path: pathlib.Path
    ready_url: str
    handle: Optional[subprocess.Popen] = None
    # The locked file for a command from instance.recording.
    stdin: Optional[IO[str]] = None

    def start(self) -> None:
        self.log_path.parent.mkdir(parents=True, exist_ok=True)
        # Append, to keep the log of failed starts.
        with open(self.log_path, 'ab') as log:
            self.handle = subprocess.Popen(
                self.command,
                env=self.environment,
                stdin=subprocess.DEVNULL if self.stdin is None else self.stdin,
                stdout=log,
                stderr=subprocess.STDOUT,
                # Ctrl+C reaches only this launcher, which stops the children in
                # order.
                start_new_session=True,
            )

    def exit_code(self) -> Optional[int]:
        return None if self.handle is None else self.handle.poll()

    def log_tail(self, lines: int = 15) -> str:
        """Returns the log's last lines, reading only its end."""
        try:
            with open(self.log_path, 'rb') as log:
                size = log.seek(0, os.SEEK_END)
                log.seek(max(0, size - _LOG_TAIL_BYTES))
                content = log.read().decode(errors='replace')
        except OSError:
            return ''
        return '\n'.join(content.rstrip('\n').split('\n')[-lines:])

    def wait_until_ready(
        self,
        timeout: float = READY_TIMEOUT_SECONDS,
        should_stop: Callable[[], bool] = lambda: False,
    ) -> None:
        """Blocks until the process is ready.

        Raises InstanceError if it exits or times out, and Interrupted
        if should_stop returns true.
        """
        deadline = time.monotonic() + timeout
        while True:
            if should_stop():
                raise Interrupted()
            code = self.exit_code()
            if code is not None:
                raise instance.InstanceError(
                    f'The {self.name} exited with code {code} while starting. '
                    f'The end of {self.log_path}:\n{self.log_tail()}'
                )
            try:
                with open_local(self.ready_url, timeout=2) as response:
                    if response.status == 200:
                        return
            except (urllib.error.URLError, OSError):
                pass
            if time.monotonic() > deadline:
                raise instance.InstanceError(
                    f'The {self.name} did not become ready within '
                    f'{int(timeout)} seconds. See {self.log_path}.'
                )
            time.sleep(0.2)

    def stop(self, timeout: float = STOP_TIMEOUT_SECONDS) -> None:
        """Asks the process to exit and kills it if it does not."""
        if self.handle is None or self.handle.poll() is not None:
            return
        self.handle.terminate()
        try:
            self.handle.wait(timeout=timeout)
        except subprocess.TimeoutExpired:
            self.handle.kill()
            self.handle.wait()


class Supervisor:
    """Runs a set of processes until one exits or a signal arrives."""

    # SIGHUP covers a closed terminal, which would otherwise leave the servers
    # running.
    _SIGNALS = (signal.SIGINT, signal.SIGTERM, signal.SIGHUP)

    def __init__(self) -> None:
        self._processes: List[Process] = []
        self._stop_requested = False
        self._previous_handlers: Dict[int, Any] = {}

    def handle_signals(self) -> None:
        """Handles stop signals from now on.

        Call before starting anything, so that a signal also stops
        servers still starting.
        """
        for signum in self._SIGNALS:
            self._previous_handlers[signum] = signal.signal(
                signum, self._request_stop
            )

    def restore_signals(self) -> None:
        for signum, handler in self._previous_handlers.items():
            signal.signal(signum, handler)
        self._previous_handlers = {}

    def start(
        self,
        process: Process,
        on_started: Callable[[Process], None] = lambda process: None,
    ) -> None:
        """Starts a process and waits until it is ready.

        on_started is called as soon as it exists. If it fails, or an
        earlier process has exited, everything is stopped.
        """
        try:
            process.start()
            self._processes.append(process)
            on_started(process)
            process.wait_until_ready(should_stop=lambda: self._stop_requested)
            # An earlier process may have exited meanwhile.
            exited = self._exited()
            if exited is not None:
                raise _exited_unexpectedly(exited)
        except BaseException:
            self.stop()
            raise

    def stop(self) -> None:
        """Stops the processes, most recently started first."""
        for process in reversed(self._processes):
            process.stop()
        self._processes = []

    def _request_stop(self, signum, frame) -> None:  # pylint: disable=unused-argument
        self._stop_requested = True

    def _exited(self) -> Optional[Process]:
        """Returns a process that has exited, if one has."""
        for process in self._processes:
            if process.exit_code() is not None:
                return process
        return None

    def wait(self, on_stopping: Callable[[], None] = lambda: None) -> int:
        """Blocks until a signal or a process exit, then stops everything.

        Returns 0 if stopped on request, otherwise 1.
        """
        failed: Optional[Process] = None
        try:
            while not self._stop_requested and failed is None:
                failed = self._exited()
                time.sleep(0.2)
        finally:
            try:
                on_stopping()
            finally:
                # Even if announcing the stop failed, for example on closed
                # output.
                self.stop()
        if failed is not None:
            raise _exited_unexpectedly(failed)
        return 0


def _exited_unexpectedly(process: Process) -> instance.InstanceError:
    return instance.InstanceError(
        f'The {process.name} exited unexpectedly with code '
        f'{process.exit_code()}. The end of {process.log_path}:\n'
        f'{process.log_tail()}'
    )


def base_environment() -> Dict[str, str]:
    """The environment children inherit from the user."""
    return dict(os.environ)
