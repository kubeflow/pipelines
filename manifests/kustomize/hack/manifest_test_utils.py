# Copyright 2026 The Kubeflow Authors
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

import json
from pathlib import Path
import subprocess

REPO_ROOT = Path(__file__).resolve().parents[3]


def render(path, allow_external_patches=False):
    command = ['kustomize', 'build', str(path)]
    if allow_external_patches:
        command.append('--load-restrictor=LoadRestrictionsNone')
    yaml = subprocess.check_output(command, text=True)
    encoded = subprocess.check_output(['yq', 'eval', '-o=json', '.', '-'],
                                      input=yaml,
                                      text=True)
    decoder = json.JSONDecoder()
    resources = []
    while encoded.strip():
        resource, end = decoder.raw_decode(encoded.lstrip())
        resources.append(resource)
        encoded = encoded.lstrip()[end:]
    return resources


def resource(resources, kind, prefix):
    exact = [
        item for item in resources
        if item['kind'] == kind and item['metadata']['name'] == prefix
    ]
    if exact:
        return exact[0]
    matches = [
        item for item in resources
        if item['kind'] == kind and item['metadata']['name'].startswith(prefix)
    ]
    assert len(matches) == 1, (kind, prefix, len(matches))
    return matches[0]
