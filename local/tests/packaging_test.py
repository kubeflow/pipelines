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
import re

import kfp_local

_PYPROJECT = pathlib.Path(__file__).parent.parent / 'pyproject.toml'
_SDK_VERSION = (
    pathlib.Path(__file__).parent.parent.parent
    / 'sdk'
    / 'python'
    / 'kfp'
    / 'version.py'
)


def test_requires_the_sdk_release_that_has_the_local_command():
    # "pip install kfp-local" must bring an SDK whose "kfp local" command
    # knows this package. The two are released together under one version,
    # so the SDK this package asks for is at least its own version.
    requirement = re.search(r'"kfp>=([0-9.]+)"', _PYPROJECT.read_text())
    assert requirement, 'kfp-local must depend on a minimum kfp version'
    assert requirement.group(1) == kfp_local.__version__


def test_is_versioned_with_the_sdk():
    if not _SDK_VERSION.is_file():
        # An installation outside the repository has no SDK source to compare.
        return
    sdk = re.search(r"__version__ = '([0-9.]+)'", _SDK_VERSION.read_text())
    assert sdk and sdk.group(1) == kfp_local.__version__
