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
"""Puts the native payload into the kfp-standalone wheel."""

import json
import os
import pathlib

from hatchling.builders.hooks.plugin.interface import BuildHookInterface

# Set by build.py to the directory it assembled.
PAYLOAD_ENV = 'KFP_LOCAL_BUILD_PAYLOAD'


class PayloadBuildHook(BuildHookInterface):
    """Includes the payload and tags the wheel for its platform."""

    def initialize(self, version: str, build_data: dict) -> None:
        if version == 'editable':
            # A development install runs a payload named at run time with
            # KFP_LOCAL_PAYLOAD_DIR.
            return
        payload = os.environ.get(PAYLOAD_ENV)
        if (
            not payload
            or not (pathlib.Path(payload) / 'manifest.json').is_file()
        ):
            raise RuntimeError(
                'A kfp-standalone wheel contains a compiled API server and the UI, '
                'which a plain build cannot produce. Build it with: '
                'python local/build.py'
            )
        manifest = json.loads(
            (pathlib.Path(payload) / 'manifest.json').read_text()
        )
        build_data['force_include'][payload] = 'kfp_standalone/_payload'
        build_data['pure_python'] = False
        # The payload holds native executables but no Python extension, so
        # the wheel is tied to the platform they were built for and to no
        # Python ABI.
        build_data['tag'] = f'py3-none-{manifest["wheel_platform_tag"]}'
        self.app.display_info(
            f'Including the {manifest.get("platform")} payload from {payload}'
        )
