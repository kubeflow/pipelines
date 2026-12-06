#!/usr/bin/env bash
#
# Copyright 2026 The Kubeflow Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#    http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

CONTROL_PLANE_IMAGE_ARTIFACTS=(
  "apiserver"
  "scheduledworkflow"
  "persistenceagent"
  "frontend"
  "metadata-writer"
  "viewer-crd-controller"
  "visualization-server"
  "cache-deployer"
  "cache-server"
  "metadata-envoy"
)
RUNTIME_IMAGE_ARTIFACTS=("driver" "launcher" "profile-controller")
REQUIRED_CI_IMAGE_ARTIFACTS=(
  "${CONTROL_PLANE_IMAGE_ARTIFACTS[@]}"
  "${RUNTIME_IMAGE_ARTIFACTS[@]}"
  "runtime-base-images"
)
ALL_CI_IMAGE_ARTIFACTS=("${REQUIRED_CI_IMAGE_ARTIFACTS[@]}" "tensorboard")
if [[ "${LOAD_TENSORBOARD_IMAGE:-false}" == true ]]; then
  REQUIRED_CI_IMAGE_ARTIFACTS+=("tensorboard")
fi
