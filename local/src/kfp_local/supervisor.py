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

# How long a process may take to become ready, and to exit when asked.
READY_TIMEOUT_SECONDS = 120.0
# The tests shorten the second one through the environment.
STOP_TIMEOUT_SECONDS = float(
    os.environ.get('KFP_LOCAL_STOP_TIMEOUT_SECONDS', '15')
)
# How much of the end of a log is read to show its last lines.
_LOG_TAIL_BYTES = 64 * 1024

# The servers listen on this machine. A proxy configured in the user's shell
# cannot reach them, or answers in their place, so requests to them never go
# through one. The servers themselves keep the user's proxy settings.
_DIRECT = urllib.request.build_opener(urllib.request.ProxyHandler({}))


def open_local(request: Any, timeout: float) -> Any:
    """Opens a URL of a local server, as ``urllib.request.urlopen`` would.

    Args:
      request: The URL, or a ``urllib.request.Request`` for it.
      timeout: Seconds to wait for the server.
    """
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
    # What the process starts with as its standard input, in place of
    # nothing: the file a command from instance.recording holds the data
    # directory by until it has recorded itself.
    stdin: Optional[IO[str]] = None

    def start(self) -> None:
        self.log_path.parent.mkdir(parents=True, exist_ok=True)
        # Appended, so the log of a failed start is still there after a
        # successful one.
        with open(self.log_path, 'ab') as log:
            self.handle = subprocess.Popen(
                self.command,
                env=self.environment,
                stdin=subprocess.DEVNULL if self.stdin is None else self.stdin,
                stdout=log,
                stderr=subprocess.STDOUT,
                # Its own process group: Ctrl+C in the terminal reaches only
                # this launcher, which then stops the children in order.
                start_new_session=True,
            )

    def exit_code(self) -> Optional[int]:
        return None if self.handle is None else self.handle.poll()

    def log_tail(self, lines: int = 15) -> str:
        """Returns the last lines of the log, reading only its end.

        The log is appended to on every start and can be large by the
        time a server fails.
        """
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
        """Blocks until the process answers its readiness URL.

        Raises:
          InstanceError: If the process exits first or does not become ready.
          Interrupted: If should_stop says so meanwhile.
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

    # Ctrl+C, a service manager's stop, and the terminal closing. Without
    # the last one, closing the terminal would end the launcher and leave
    # its servers running.
    _SIGNALS = (signal.SIGINT, signal.SIGTERM, signal.SIGHUP)

    def __init__(self) -> None:
        self._processes: List[Process] = []
        self._stop_requested = False
        self._previous_handlers: Dict[int, Any] = {}

    def handle_signals(self) -> None:
        """Turns stop signals into an orderly stop, from now on.

        Called before the first process starts: a signal that arrives
        while the servers are starting must stop the ones already started.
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
        """Starts a process and waits for it to become ready.

        on_started is called as soon as the process exists, before it is
        ready. A failure stops every process started so far, and so does
        a process started earlier that has exited by the time this one
        is ready.
        """
        try:
            process.start()
            self._processes.append(process)
            on_started(process)
            process.wait_until_ready(should_stop=lambda: self._stop_requested)
            # A process started earlier may have exited meanwhile. That
            # the new one is ready does not show it.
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
        """Blocks until a signal arrives or a process exits, then stops all.

        Returns:
          0 after a requested stop, 1 if a process exited by itself.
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
                # Also when the caller could not announce the stop, for
                # example because its output is closed.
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
    """The environment children inherit: the user's, so that Docker and
    proxies are configured as in the user's shell."""
    return dict(os.environ)
