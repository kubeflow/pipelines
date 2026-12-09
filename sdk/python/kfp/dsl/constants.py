# Copyright 2021 The Kubeflow Authors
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
"""Constants."""

import re

# KFP Python executor flags. Component and pipeline preview opt-outs both
# compile to the disable flag because task arguments always reach the producer.
DISABLE_ARTIFACT_PREVIEWS_FLAG = '--disable_artifact_previews'
ARTIFACT_PREVIEW_SCHEMA_ONLY_FLAG = '--artifact_preview_schema_only'

# Workspace-related constants
WORKSPACE_MOUNT_PATH = '/kfp-workspace'
# Matches the workspace mount path as a path of its own, as
# mentionsWorkspacePath does in the backend driver, which mounts the workspace
# for such a value. It matches in --out=/kfp-workspace/data and
# /kfp-workspace:/opt/lib, but not in /kfp-workspace-backup/x or
# s3://bucket/kfp-workspace/x.
WORKSPACE_MOUNT_PATH_PATTERN = re.compile(
    r'(?<![a-zA-Z0-9/._~-])'
    + re.escape(WORKSPACE_MOUNT_PATH)
    + r'(?![a-zA-Z0-9._~-])'
)

# Unit constants for k8s size string.
_E = 10**18  # Exa
_EI = 1 << 60  # Exa: power-of-two approximate
_P = 10**15  # Peta
_PI = 1 << 50  # Peta: power-of-two approximate
# noinspection PyShadowingBuiltins
_T = 10**12  # Tera
_TI = 1 << 40  # Tera: power-of-two approximate
_G = 10**9  # Giga
_GI = 1 << 30  # Giga: power-of-two approximate
_M = 10**6  # Mega
_MI = 1 << 20  # Mega: power-of-two approximate
_K = 10**3  # Kilo
_KI = 1 << 10  # Kilo: power-of-two approximate
