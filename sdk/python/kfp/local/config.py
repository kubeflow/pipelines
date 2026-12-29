# Copyright 2023 The Kubeflow Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#      http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
"""Objects for configuring local execution."""

import abc
import contextlib
import contextvars
import copy
import dataclasses
import os
import tempfile
import threading
from typing import Iterator, Optional, Union

from kfp import local


class LocalRunnerType(abc.ABC):
    """The ABC for user-facing Runner configurations.

    Subclasses should be a dataclass.

    They should implement a .validate() method.
    """

    @abc.abstractmethod
    def validate(self) -> None:
        """Validates that the configuration arguments provided by the user are
        valid."""
        raise NotImplementedError


@dataclasses.dataclass
class SubprocessRunner:
    """Runner that indicates that local tasks should be run in a subprocess.

    Args:
        use_venv: Whether to run the subprocess in a virtual environment. If True, dependencies will be installed in the virtual environment. If False, dependencies will be installed in the current environment. Using a virtual environment is recommended.
        serialize_pip_installs: Whether to serialize pip installations across parallel tasks to avoid race conditions. Default is True for safety.
        max_concurrent_pip_installs: Maximum number of concurrent pip installations when serialize_pip_installs=False. Default is 1.
    """

    use_venv: bool = True
    serialize_pip_installs: bool = True
    max_concurrent_pip_installs: int = 1

    def __post_init__(self):
        """Configure the pip install manager when the runner is created."""
        # Lazy import to avoid circular imports
        from kfp.local.pip_install_manager import pip_install_manager

        pip_install_manager.configure(
            serialize_installs=self.serialize_pip_installs,
            max_concurrent=self.max_concurrent_pip_installs,
        )


class DockerRunner:
    """Runner that indicates that local tasks should be run as a Docker
    container."""

    DOCKER_CONTAINER_RUN_ARGS = {
        # for available run parameters:
        # https://docker-py.readthedocs.io/en/stable/containers.html
        'image',
        'command',
        'auto_remove',
        'blkio_weight_device',
        'blkio_weight',
        'cap_add',
        'cap_drop',
        'cgroup_parent',
        'cgroupns',
        'cpu_count',
        'cpu_percent',
        'cpu_period',
        'cpu_quota',
        'cpu_rt_period',
        'cpu_rt_runtime',
        'cpu_shares',
        'cpuset_cpus',
        'cpuset_mems',
        'detach',
        'device_cgroup_rules',
        'device_read_bps',
        'device_read_iops',
        'device_write_bps',
        'device_write_iops',
        'devices',
        'device_requests',
        'dns',
        'dns_opt',
        'dns_search',
        'domainname',
        'entrypoint',
        'environment',
        'extra_hosts',
        'group_add',
        'healthcheck',
        'hostname',
        'init',
        'init_path',
        'ipc_mode',
        'isolation',
        'kernel_memory',
        'labels',
        'links',
        'log_config',
        'lxc_conf',
        'mac_address',
        'mem_limit',
        'mem_reservation',
        'mem_swappiness',
        'memswap_limit',
        'mounts',
        'name',
        'nano_cpus',
        'network',
        'network_disabled',
        'network_mode',
        'networking_config',
        'oom_kill_disable',
        'oom_score_adj',
        'pid_mode',
        'pids_limit',
        'platform',
        'ports',
        'privileged',
        'publish_all_ports',
        'read_only',
        'remove',
        'restart_policy',
        'runtime',
        'security_opt',
        'shm_size',
        'stdin_open',
        'stdout',
        'stderr',
        'stop_signal',
        'storage_opt',
        'stream',
        'sysctls',
        'tmpfs',
        'tty',
        'ulimits',
        'use_config_proxy',
        'user',
        'userns_mode',
        'uts_mode',
        'version',
        'volume_driver',
        'volumes',
        'working_dir',
    }

    def __init__(
        self, max_concurrent_pip_installs: int = 1, **container_run_args
    ):
        """Runner constructor, taking any arguments to propagate to
        `containers.run` in the `docker` SDK.

        Args:
            max_concurrent_pip_installs: Maximum number of concurrent pip installations across docker containers. Default is 1.
            **container_run_args: Keyword arguments that comport with `containers.run` in the `docker` SDK, with some exceptions (see below).

        `containers.run` arguments are supported with the following exceptions:
        - image
        - command
        - volumes

        Raises:
            ImportError: Raised when `docker` is not installed
            ValueError: Raised when unsupported `containers.run` arguments are supplied
        """
        try:
            import docker  # noqa
        except ImportError as e:
            raise ImportError(
                f"Package 'docker' must be installed to use {DockerRunner.__name__!r}. Install it using 'pip install docker'."
            ) from e

        unsupported_args = (
            container_run_args.keys() - self.DOCKER_CONTAINER_RUN_ARGS
        )

        if unsupported_args:
            raise ValueError(
                f'Unsupported `docker run` arguments, see Package `docker` for details: {", ".join(unsupported_args)}'
            )

        excess_args: set = (
            set(['image', 'command', 'volumes']) & container_run_args.keys()
        )

        if excess_args:
            raise ValueError(
                f'The following docker run arguments should not be specified: {", ".join(excess_args)}'
            )

        self.container_run_args = container_run_args
        self.max_concurrent_pip_installs = max_concurrent_pip_installs

        # Configure docker pip install manager
        # Lazy import to avoid circular imports
        from kfp.local.pip_install_manager import pip_install_manager

        pip_install_manager.configure_docker(max_concurrent_pip_installs)


class LocalExecutionConfig:
    instance = None
    _workspace_lock = threading.Lock()

    _active_run: contextvars.ContextVar['LocalExecutionConfig'] = (
        contextvars.ContextVar('kfp_local_run')
    )

    def __init__(
        self,
        runner: SubprocessRunner,
        pipeline_root: str,
        workspace_root: Optional[str],
        raise_on_error: bool,
        enable_caching: bool = False,
        cache_root: Optional[str] = None,
    ) -> None:
        permitted_runners = (SubprocessRunner, DockerRunner)
        if not isinstance(runner, permitted_runners):
            permitted_runner_names = '. '.join(
                permitted_runner.__name__
                for permitted_runner in permitted_runners
            )
            raise ValueError(
                f'Got unknown runner {runner} of type '
                f'{runner.__class__.__name__}. Runner should be one of the '
                f'following types: {permitted_runner_names}.'
            )
        self.runner = runner
        self.pipeline_root = pipeline_root
        self._workspace_root = workspace_root
        self._temporary_workspace: Optional[tempfile.TemporaryDirectory] = None
        self._standalone_tasks = 0
        self.raise_on_error = raise_on_error
        self.enable_caching = enable_caching
        self.cache_root = cache_root
        type(self).instance = self

    @classmethod
    def current(cls) -> Optional['LocalExecutionConfig']:
        """Use the active run's settings even if local.init runs again."""
        return cls._active_run.get(cls.instance)

    @contextlib.contextmanager
    def standalone_task(self) -> Iterator['LocalExecutionConfig']:
        """Keep the session and its workspace alive for a standalone task."""
        with self._workspace_lock:
            self._standalone_tasks += 1
        token = self._active_run.set(self)
        try:
            yield self
        finally:
            self._active_run.reset(token)
            with self._workspace_lock:
                self._standalone_tasks -= 1

    @contextlib.contextmanager
    def pipeline_run(self) -> Iterator['LocalExecutionConfig']:
        """Give a graph and its worker tasks one private scratch directory."""
        with self._workspace_lock:
            run = copy.copy(self)
            # A graph can take ownership of a preallocated directory only
            # when no standalone task is still using it.
            if self._standalone_tasks:
                run._temporary_workspace = None
            else:
                self._temporary_workspace = None
        token = self._active_run.set(run)
        try:
            yield run
        finally:
            self._active_run.reset(token)
            run.cleanup_temporary_workspace()

    @property
    def workspace_root(self) -> str:
        """Return the caller's workspace or allocate one for this run."""
        if self._workspace_root is not None:
            return self._workspace_root
        # Parallel tasks may be the first to request the workspace.
        with self._workspace_lock:
            if self._temporary_workspace is None:
                self._temporary_workspace = tempfile.TemporaryDirectory(
                    prefix='kfp-workspace-'
                )
            return self._temporary_workspace.name

    def cleanup_temporary_workspace(self) -> None:
        """Release only the workspace created by this session."""
        if self._temporary_workspace is not None:
            self._temporary_workspace.cleanup()
            self._temporary_workspace = None

    @classmethod
    def validate(cls):
        if cls.instance is None:
            raise RuntimeError(
                f"Local environment not initialized. Please run '{local.__name__}.{init.__name__}()' before executing tasks locally."
            )


def init(
    # annotate with subclasses, not parent class, for more helpful ref docs
    runner: Union[SubprocessRunner, DockerRunner],
    pipeline_root: str = './local_outputs',
    workspace_root: Optional[str] = None,
    raise_on_error: bool = True,
    enable_caching: bool = False,
    cache_root: Optional[str] = None,
) -> None:
    """Initializes a local execution session.

    Once called, components can be invoked locally outside of a pipeline definition.

    Args:
        runner: The runner to use. Supported runners: kfp.local.SubprocessRunner and kfp.local.DockerRunner.
        pipeline_root: Destination for task outputs.
        workspace_root: Directory to use as workspace. If None, a temporary directory will be created as needed and cleaned up after the pipeline run. Caller-provided directories are preserved.
        raise_on_error: If True, raises an exception when a local task execution fails. If False, fails gracefully and does not terminate the current program.
        enable_caching: If True, enables local task output caching (off by default). Tasks with `set_caching_options(enable_caching=False)` still bypass the cache.
        cache_root: Directory used to store cache entries. If None, defaults to `{pipeline_root}/.kfp_cache`.
    """
    # updates a global config
    pipeline_root = os.path.abspath(pipeline_root)
    if cache_root is not None:
        cache_root = os.path.abspath(cache_root)

    LocalExecutionConfig(
        runner=runner,
        pipeline_root=pipeline_root,
        workspace_root=workspace_root,
        raise_on_error=raise_on_error,
        enable_caching=enable_caching,
        cache_root=cache_root,
    )

    # Reset the local cache singleton so a new LocalCache is created against
    # the (possibly new) cache_root on first use.
    from kfp.local import cache as _cache_module

    _cache_module.reset_local_cache_singleton()
