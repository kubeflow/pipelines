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

import kfp_standalone
import pytest

_PYPROJECT = pathlib.Path(__file__).parent.parent / 'pyproject.toml'
_SDK_PYPROJECT = (
    pathlib.Path(__file__).parent.parent.parent
    / 'sdk'
    / 'python'
    / 'pyproject.toml'
)
_SDK_VERSION = (
    pathlib.Path(__file__).parent.parent.parent
    / 'sdk'
    / 'python'
    / 'kfp'
    / 'version.py'
)


def test_requires_the_sdk_of_its_own_version() -> None:
    # The SDK's "kfp local" command and this package are released together
    # and must come from the same sources, so this package asks for exactly
    # the SDK of its own version.
    requirement = re.search(r'"kfp==([0-9.]+)"', _PYPROJECT.read_text())
    assert requirement, 'kfp-standalone must pin the kfp version'
    assert requirement.group(1) == kfp_standalone.__version__


def test_is_what_the_sdk_extra_installs() -> None:
    # pip install "kfp[local]" is how users get this package: the extra
    # names it, at the SDK's own version.
    if not _SDK_PYPROJECT.is_file():
        pytest.skip('not in a checkout of the repository')
    extra = re.search(
        r'^local = \["kfp-standalone==([0-9.]+)"\]$',
        _SDK_PYPROJECT.read_text(),
        re.MULTILINE,
    )
    assert extra, 'the SDK has no "local" extra that installs kfp-standalone'
    assert extra.group(1) == kfp_standalone.__version__
    name = re.search(
        r'^name = "([^"]+)"$', _PYPROJECT.read_text(), re.MULTILINE
    )
    assert name.group(1) == 'kfp-standalone'


def test_is_versioned_with_the_sdk() -> None:
    if not _SDK_VERSION.is_file():
        # An installation outside the repository has no SDK source to compare.
        return
    sdk = re.search(r"__version__ = '([0-9.]+)'", _SDK_VERSION.read_text())
    assert sdk and sdk.group(1) == kfp_standalone.__version__
