#!/bin/bash
#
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

# This is a wrapper script on top of test.sh, it installs required dependencies.

set -ex

DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" > /dev/null && pwd)"
TMP="$(mktemp -d)"

# Add TMP to PATH
PATH="$TMP:$PATH"

pushd "${TMP}"

# Install kustomize
KUSTOMIZE_VERSION=5.2.1
KUSTOMIZE_SHA256=88346543206b889f9287c0b92c70708040ecd5aad54dd33019c4d6579cd24de8
kustomize_archive="kustomize_v${KUSTOMIZE_VERSION}_linux_amd64.tar.gz"
curl -fsSL --retry 5 --retry-all-errors \
  "https://github.com/kubernetes-sigs/kustomize/releases/download/kustomize/v${KUSTOMIZE_VERSION}/${kustomize_archive}" \
  --output "${kustomize_archive}"
echo "${KUSTOMIZE_SHA256}  ${kustomize_archive}" | sha256sum -c -
tar -xzf "${kustomize_archive}" kustomize
chmod +x kustomize

# Build pinned yq with the repository's patched Go toolchain and dependencies.
(cd "${DIR}/../../../backend/api/tools" && \
  GOTOOLCHAIN=local go build -mod=readonly -o "${TMP}/yq" github.com/mikefarah/yq/v4)

# Install kpt
KPT_VERSION=1.0.0-beta.54
# Reference: https://github.com/kptdev/kpt/releases/tag/v1.0.0-beta.54
curl -s -LO "https://github.com/kptdev/kpt/releases/download/v${KPT_VERSION}/kpt_linux_amd64"
chmod +x kpt_linux_amd64
mv kpt_linux_amd64 kpt
popd

# trigger real unit tests
${DIR}/test.sh
# verify release script runs properly

${DIR}/release.sh v1.2.3-dummy
# --no-pager sends output to stdout
# Show git diff, so people can manually verify results of the release script
git --no-pager diff
