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

import pathlib
import shutil
import subprocess

import pytest

_LOCAL = pathlib.Path(__file__).parent.parent


def _clean_data(data_dir: pathlib.Path) -> subprocess.CompletedProcess:
    return subprocess.run(
        ['make', '-C', str(_LOCAL), 'clean-data', f'DATA_DIR={data_dir}'],
        capture_output=True,
        text=True,
        check=False,
    )


# Stopping the server leaves a running task's container running, and only
# the database says whose it is. "make clean-data" deleted the database all
# the same, and nothing was left that would ever stop the container.
def test_clean_data_keeps_the_records_of_tasks_that_were_not_released(
    tmp_path: pathlib.Path,
) -> None:
    if shutil.which('make') is None:
        pytest.skip('make is not installed')
    data_dir = tmp_path / 'data'
    # As the server leaves it when it is stopped while a task runs.
    attempt = data_dir / 'runtime' / 'staging' / 'attempt-of-a-running-task'
    attempt.mkdir(parents=True)
    database = data_dir / 'metadata.sqlite'
    database.write_text('')

    refused = _clean_data(data_dir)

    assert refused.returncode != 0
    assert 'have not been released' in refused.stdout
    assert 'attempt-of-a-running-task' in refused.stdout
    assert database.exists()

    # Released, as the end of its run or "kfp local gc" leaves it.
    attempt.rmdir()
    cleaned = _clean_data(data_dir)
    assert cleaned.returncode == 0, cleaned.stderr
    assert not data_dir.exists()
