#!/bin/bash -ex
# Copyright 2020 Kubeflow Pipelines contributors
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

set -eo pipefail

SETUP_ENV="${SETUP_ENV:-true}"
PYTEST_PARALLEL_WORKERS="${PYTEST_PARALLEL_WORKERS:-2}"

if [ "${SETUP_ENV}" = "true" ]; then
  # Generate proto files (requires Docker)
  make -C sdk generate-python

  # Sync all dependencies using uv (includes google_cloud_pipeline_components, docker)
  uv sync --extra ci

  # Install workspace packages in editable mode
  uv pip install -e sdk/python
fi

runtime_dist_dir=$(mktemp -d)
trap 'rm -rf "$runtime_dist_dir"' EXIT
uv build --package kfp --wheel --out-dir "$runtime_dist_dir"
runtime_wheels=("$runtime_dist_dir"/kfp-*.whl)
if [[ ${#runtime_wheels[@]} -ne 1 || ! -f "${runtime_wheels[0]}" ]]; then
  echo "Expected exactly one freshly built kfp wheel in $runtime_dist_dir" >&2
  exit 1
fi

# Install the exact checkout once-built wheel in every component. Docker-backed
# cases bind-mount this file read-only at the same absolute path.
export KFP_PACKAGE_PATH="${runtime_wheels[0]}"

# The notebook and lightweight fixtures share one daemon across xdist workers.
# Verify the tag after pulling: the SDK immediately looks it up by name.
source "$(dirname "${BASH_SOURCE[0]}")/../.github/resources/scripts/helper-functions.sh"
pull_and_verify() {
  docker pull "$1" && docker image inspect "$1" >/dev/null
}

for image in python:3.11 registry.access.redhat.com/ubi9/python-311:latest; do
  if ! docker image inspect "$image" >/dev/null 2>&1; then
    retry 3 5 pull_and_verify "$image"
  fi
done

# Schedule the DockerRunner class together so workers do not race container creation.
# Keep pytest capture enabled: xdist cannot forward worker stdout/stderr with -s.
uv run python -m pytest sdk/python/test --ignore=sdk/python/test/runtime \
  -v -m regression --cov=kfp --dist=loadscope -n "${PYTEST_PARALLEL_WORKERS}" \
  --durations=30 --durations-min=0.1 --junitxml=sdk-regression.xml \
  2>&1 | tee sdk-regression.log || {
    status=$?
    # Never replay container creation after an ambiguous daemon timeout.
    timeout 10s docker info --format 'containers={{.Containers}} running={{.ContainersRunning}} driver={{.Driver}} cpus={{.NCPU}} memory={{.MemTotal}}' || true
    exit "$status"
  }

uv run python -m pytest sdk/python/test/runtime -v -m regression \
    --cov=kfp --cov-append -n "${PYTEST_PARALLEL_WORKERS}" \
    --durations=30 --durations-min=0.1 --junitxml=sdk-regression-runtime.xml \
    2>&1 | tee sdk-regression-runtime.log
