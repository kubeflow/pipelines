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

import fcntl
import io
import os
import pathlib
import shutil
import subprocess
import sys
from typing import List

import pytest
from kfp_local import instance, runtime

_LOCAL = pathlib.Path(__file__).parent.parent


def _clean_data(data_dir: pathlib.Path) -> subprocess.CompletedProcess:
    if shutil.which('make') is None:
        pytest.skip('make is not installed')
    return subprocess.run(
        [
            'make',
            '-C',
            str(_LOCAL),
            'clean-data',
            f'DATA_DIR={data_dir}',
            # Use the Python that runs the tests.
            f'PYTHON={sys.executable}',
        ],
        capture_output=True,
        text=True,
        check=False,
    )


def _left(data_dir: pathlib.Path) -> List[str]:
    return sorted(entry.name for entry in data_dir.iterdir())


# What remains after cleaning: the mark and the locks.
_LOCKS = [
    'kfp-local.installation',
    'lock',
    'metadata.sqlite.use.lock',
    'metadata.sqlite.worker.lock',
]


def _set_up(data_dir: pathlib.Path) -> None:
    """Leaves the mark and lock of a launcher in a directory."""
    (data_dir / instance.MARKER_FILE).write_text(instance.MARKER_TEXT)
    (data_dir / 'lock').touch()


# Only the database says whose a running container is, so it is kept while tasks
# are unreleased.
def test_clean_data_keeps_the_records_of_tasks_that_were_not_released(
    tmp_path: pathlib.Path,
) -> None:
    data_dir = tmp_path / 'data'
    # As the server leaves it when it is stopped while a task runs.
    attempt = data_dir / 'runtime' / 'staging' / 'attempt-of-a-running-task'
    attempt.mkdir(parents=True)
    database = data_dir / 'metadata.sqlite'
    database.write_text('')
    _set_up(data_dir)

    refused = _clean_data(data_dir)

    assert refused.returncode != 0
    assert 'have not been released' in refused.stderr
    assert 'attempt-of-a-running-task' in refused.stderr
    assert database.exists()

    # Released, as the end of its run or "kfp local gc" leaves it.
    attempt.rmdir()
    cleaned = _clean_data(data_dir)
    assert cleaned.returncode == 0, cleaned.stderr
    assert _left(data_dir) == _LOCKS


# Nothing is deleted while a launcher or server holds the directory, even
# unrecorded.
def test_clean_data_keeps_what_a_launcher_or_a_server_holds(
    tmp_path: pathlib.Path,
) -> None:
    data_dir = instance.resolve_data_dir(str(tmp_path / 'data'))
    (data_dir / 'artifacts').mkdir(parents=True)
    artifact = data_dir / 'artifacts' / 'model'
    artifact.write_text('weights')
    database = data_dir / 'metadata.sqlite'
    database.write_text('')
    (data_dir / instance.MARKER_FILE).write_text(instance.MARKER_TEXT)

    # A launcher that has not recorded itself yet.
    with instance.exclusive(data_dir):
        refused = _clean_data(data_dir)
    assert refused.returncode != 0
    assert 'already running over' in refused.stderr
    assert database.exists() and artifact.exists()

    # An API server that somebody started by hand, as it holds its lock.
    with open(instance.worker_lock_path(data_dir), 'a+') as held:
        fcntl.flock(held, fcntl.LOCK_EX | fcntl.LOCK_NB)
        held.write(str(os.getpid()) + '\n\n')
        held.flush()
        refused = _clean_data(data_dir)
    assert refused.returncode != 0
    assert f'by process {os.getpid()}' in refused.stderr
    assert database.exists() and artifact.exists()

    # Neither is there any more.
    cleaned = _clean_data(data_dir)
    assert cleaned.returncode == 0, cleaned.stderr
    assert _left(data_dir) == _LOCKS


def _project(directory: pathlib.Path) -> List[str]:
    """Makes a directory with somebody's work in it, under names an
    installation uses too, and returns what is in it."""
    (directory / 'logs').mkdir(parents=True)
    (directory / 'logs' / 'training.log').write_text('epoch 1')
    (directory / 'artifacts').mkdir()
    (directory / 'artifacts' / 'model.bin').write_text('weights')
    (directory / 'notebooks').mkdir()
    (directory / 'notebooks' / 'explore.ipynb').write_text('{}')
    (directory / 'train.py').write_text('print("training")')
    return _left(directory)


# A mistyped DATA_DIR must not be deleted.
def test_clean_data_leaves_a_directory_that_is_not_an_installation(
    tmp_path: pathlib.Path,
) -> None:
    project = tmp_path / 'project'
    there = _project(project)

    refused = _clean_data(project)

    assert refused.returncode != 0
    assert 'is not the data directory' in refused.stderr
    assert _left(project) == there
    assert (project / 'artifacts' / 'model.bin').read_text() == 'weights'
    assert (project / 'logs' / 'training.log').exists()


# The data directory may be a project, whose own files are kept.
def test_clean_data_deletes_only_what_an_installation_keeps(
    tmp_path: pathlib.Path,
) -> None:
    data_dir = tmp_path / 'project'
    (data_dir / 'notebooks').mkdir(parents=True)
    (data_dir / 'notebooks' / 'explore.ipynb').write_text('{}')
    (data_dir / 'train.py').write_text('print("training")')
    # Including names that servers once recorded themselves under.
    (data_dir / 'servers').mkdir()
    (data_dir / 'servers' / 'inventory.yaml').write_text('hosts: []')
    (data_dir / 'instance.ui').write_text('theirs')
    (data_dir / 'instance.apiserver').mkdir()
    (data_dir / 'instance.apiserver' / 'notes.txt').write_text('theirs')
    # As a launcher and its servers leave it.
    _set_up(data_dir)
    for name in (
        'metadata.sqlite',
        'metadata.sqlite-wal',
        'metadata.sqlite-shm',
    ):
        (data_dir / name).write_text('')
    for directory in (
        'artifacts/v2',
        'logs',
        'runtime/staging',
        'runtime/workspaces',
    ):
        (data_dir / directory).mkdir(parents=True)
    (data_dir / 'logs' / 'apiserver.log').write_text('started')

    cleaned = _clean_data(data_dir)

    assert cleaned.returncode == 0, cleaned.stderr
    assert _left(data_dir) == sorted(
        [
            *_LOCKS,
            'instance.apiserver',
            'instance.ui',
            'notebooks',
            'servers',
            'train.py',
        ]
    )
    assert (data_dir / 'notebooks' / 'explore.ipynb').exists()
    assert (data_dir / 'servers' / 'inventory.yaml').exists()
    assert (data_dir / 'instance.ui').read_text() == 'theirs'
    assert (data_dir / 'instance.apiserver' / 'notes.txt').exists()


def test_clean_data_of_no_data_does_nothing(tmp_path: pathlib.Path) -> None:
    cleaned = _clean_data(tmp_path / 'data')
    assert cleaned.returncode == 0, cleaned.stderr
    assert not (tmp_path / 'data').exists()


# An empty DATA_DIR must not mean the user's own installation. Called directly,
# because make would get the real home directory.
def test_clean_data_without_a_data_directory_deletes_nothing(
    tmp_path: pathlib.Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setenv('XDG_DATA_HOME', str(tmp_path))
    default = instance.default_data_dir()
    assert default == tmp_path / 'kfp-local'
    default.mkdir()
    (default / 'metadata.sqlite').write_text('')
    out, err = io.StringIO(), io.StringIO()

    assert runtime.delete_data('', out=out, err=err) == 1

    assert 'No data directory was named' in err.getvalue()
    assert out.getvalue() == ''
    assert (default / 'metadata.sqlite').exists()
