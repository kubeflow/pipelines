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

The package bundles the KFP API server and UI. ``kfp local ui`` starts
both; pipelines are then submitted with the regular KFP SDK or the UI
and run as local Docker containers.
"""

__version__ = '2.17.0'

# Version of the contract between the SDK and this package: the SDK's
# ``kfp local`` command group calls ``cli.main``, and a client that is given
# ``host='local'`` calls ``instance.running_instances``. The SDK refuses a
# package that speaks a different one instead of failing in an arbitrary
# place.
CLI_PROTOCOL = 1
