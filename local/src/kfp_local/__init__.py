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
"""Runs Kubeflow Pipelines on one machine, without Kubernetes.

``kfp local ui`` starts the bundled API server and UI.
"""

__version__ = '2.18.0'

# Version of the contract with the SDK, which calls ``cli.main`` and
# ``instance.running_instances``. The SDK refuses any other version.
CLI_PROTOCOL = 1
