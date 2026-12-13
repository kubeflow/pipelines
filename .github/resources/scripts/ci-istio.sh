#!/usr/bin/env bash
# Copyright 2026 The Kubeflow Authors
# SPDX-License-Identifier: Apache-2.0

# Keep Istio and the profile controller on the same tested distribution revision.
KUBEFLOW_MANIFESTS_SHA="2b97be072f7d8889a2404c00fcaac2027bdac17c"

apply_ci_istio() {
  local base=https://github.com/kubeflow/community-distribution/common/istio
  kubectl apply -k "$base/istio-crds/base?ref=$KUBEFLOW_MANIFESTS_SHA"
  kubectl apply -k "$base/istio-namespace/base?ref=$KUBEFLOW_MANIFESTS_SHA"
  kubectl apply -k "$base/istio-install/base?ref=$KUBEFLOW_MANIFESTS_SHA"
}
