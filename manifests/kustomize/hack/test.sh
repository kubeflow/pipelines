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

# This script quickly tests whether major entrances of the manifests folder can
# be hydrated. Maybe we can improve on it to provide snapshot diff.

set -exo pipefail

DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" > /dev/null && pwd)"
MANIFESTS_DIR="${DIR}/.."

# Verify required tools are installed and show their versions.
kubectl version --client=true
kustomize version
kpt version

# These kustomization.yaml folders expect using kubectl kustomize (kustomize v2).
kubectl kustomize "${MANIFESTS_DIR}/cluster-scoped-resources" >/dev/null
kustomization_yamls=(
  "base/installs/generic"
  "env/aws"
  "env/dev"
  "env/dev/postgresql"
  "env/gcp"
  "env/platform-agnostic"
  "env/platform-agnostic-postgresql"
)
for path in "${kustomization_yamls[@]}"
do
  kubectl kustomize "${MANIFESTS_DIR}/${path}" | yq eval -o=json '.' - | \
    python3 "${DIR}/schedule_writer_rbac_test.py" standalone
done

# These kustomization.yaml folders expect using kustomize v3+.
kustomization_yamls_v3=(
  "base/installs/multi-user"
  "env/plain-multi-user"
  "env/platform-agnostic-multi-user"
  "env/platform-agnostic-multi-user-postgresql"
)
for path in "${kustomization_yamls_v3[@]}"
do
  {
    kustomize build "${MANIFESTS_DIR}/${path}" | yq eval -o=json '.' - || exit 1
    # The base installation expects metacontroller to be installed separately.
    if [[ "${path}" == "base/installs/multi-user" ]]; then
      kustomize build "${MANIFESTS_DIR}/third-party/metacontroller/base" | \
        yq eval -o=json '.' - || exit 1
    fi
  } | python3 "${DIR}/profile_controller_networkpolicy_test.py"
  kustomize build "${MANIFESTS_DIR}/${path}" | yq eval -o=json '.' - | \
    python3 "${DIR}/schedule_writer_rbac_test.py" multi-user
done

kustomize build "${DIR}/testdata/profile-controller-custom-namespace" | \
  yq eval -o=json '.' - | python3 "${DIR}/profile_controller_namespace_test.py"

python3 "${DIR}/metacontroller_crd_test.py"
python3 "${DIR}/tensorboard_signing_key_test.py"
python3 "${DIR}/apiserver_probe_test.py"
python3 "${DIR}/driver_plugin_test.py"
python3 "${DIR}/ci_mysql_image_test.py"
python3 "${DIR}/yq_release_test.py"
python3 "${DIR}/scheduledworkflow_leader_election_test.py"
python3 "${DIR}/postgresql_tls_test.py"

kpt pkg tree "${MANIFESTS_DIR}" >/dev/null
