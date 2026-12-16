#!/usr/bin/env bash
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
# Preinstall released SDKs for cache tests or the checkout SDK for MLflow.
set -euo pipefail

cluster_name=${1:?Usage: build-cache-fixture-image.sh CLUSTER_NAME OUTPUT_DIRECTORY [cache|mlflow]}
output_directory=${2:?Usage: build-cache-fixture-image.sh CLUSTER_NAME OUTPUT_DIRECTORY [cache|mlflow]}
repo_root=$(git rev-parse --show-toplevel)
cd "$repo_root"
source .github/resources/scripts/helper-functions.sh

nodes=$(kind get nodes --name "$cluster_name")
if [[ -z "$nodes" ]]; then
  echo "No Kind nodes found for $cluster_name." >&2
  exit 1
fi
node=${nodes%%$'\n'*}
platform=$(runtime_image_platform "$cluster_name")
# Deployment already verified this exact preloaded base. Export it back to the
# host so preparing the fixture cannot introduce another registry dependency.
build_context=$(mktemp -d)
trap 'rm -rf "$build_context"' EXIT
cp backend/test/v2/resources/cache-image/Dockerfile "$build_context/Dockerfile"
mode=${3:-cache}
case "$mode" in
  cache)
    matrix=$(python .github/resources/scripts/prepare_cache_fixtures.py --image-matrix)
    ;;
  mlflow)
    # Build from the actual checkout, including the synthetic queue commit.
    uv build --package kfp --wheel --out-dir "$build_context/wheels"
    wheels=("$build_context"/wheels/kfp-*.whl)
    if [[ ${#wheels[@]} != 1 || ! -f "${wheels[0]}" ]]; then
      echo "Expected exactly one freshly built kfp wheel." >&2
      exit 1
    fi
    version=${wheels[0]##*/kfp-}
    mlflow_image="kfp-mlflow-fixture:$(git rev-parse HEAD)"
    matrix="python:3.11 ${version%%-*} $mlflow_image"
    ;;
  *) echo "Expected cache or mlflow fixture mode." >&2; exit 1 ;;
esac
while read -r base version image; do
  archive="$build_context/base.tar"
  # The transfer exporter can return before its asynchronous stdout copy
  # finishes. Local export waits for every archive byte and reports write errors.
  if ! docker exec "$node" ctr --namespace=k8s.io images export --local --platform "$platform" - "docker.io/library/$base" > "$archive"; then
    echo "Failed to export preloaded image $base from $node; check containerd's error above." >&2
    exit 1
  fi
  # A successful exporter must produce a complete tar with Docker's image
  # manifest. Keep validation output separate from the binary archive.
  if ! tar -tf "$archive" > "$build_context/archive-contents" || \
    ! grep -qx 'manifest.json' "$build_context/archive-contents"; then
    echo "Invalid or incomplete image archive for $base from $node; re-export the preloaded image." >&2
    exit 1
  fi
  if ! docker load --input "$archive"; then
    echo "Failed to load exported image $base into Docker; check the image archive and Docker's error above." >&2
    exit 1
  fi
  rm "$archive"
  if [[ $mode == cache ]]; then
    # Version 2.13.0 is published only as an sdist. Keep released SDK coverage.
    mkdir -p "$build_context/wheels"
    python -m pip wheel --disable-pip-version-check --retries 3 --timeout 30 \
      --no-deps --wheel-dir "$build_context/wheels" "kfp==$version"
  fi
  # Use the daemon's preloaded image; installation itself stays offline.
  DOCKER_BUILDKIT=0 docker build --network=none --pull=false \
    --build-arg "PYTHON_BASE=$base" --build-arg "KFP_VERSION=$version" \
    --file "$build_context/Dockerfile" --tag "$image" "$build_context"
  # Like every other Kind image load in CI, retry: the docker save stream into
  # the node is occasionally truncated ("unexpected EOF", "short read"), and a
  # repeated load skips images the node already has.
  retry 3 "${KIND_LOAD_RETRY_INTERVAL:-10}" kind load docker-image --name "$cluster_name" "$image"
  rm -rf "$build_context/wheels"
done <<< "$matrix"
if [[ $mode == mlflow ]]; then
  uv run --no-project --with-requirements .github/scripts/requirements.txt \
    python .github/resources/scripts/prepare_cache_fixtures.py "$output_directory" --mlflow-image "$mlflow_image"
else
  python .github/resources/scripts/prepare_cache_fixtures.py "$output_directory"
fi
