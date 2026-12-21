#!/usr/bin/env bash
# Copyright 2026 The Kubeflow Authors
# SPDX-License-Identifier: Apache-2.0

# Keep each probe independent. Deployment can fail before any images arrive
# or while the Kind API is unreachable. Never dump pod specs or environment.
set -u
images="images_${GITHUB_RUN_ID}"
echo "Deployment failed. Compare extracted image usage with the last Artifact download progress line."
df -h . || true
if [[ -d "$images" ]]; then
  timeout -k 2 10 du -sh "$images" || true
else
  echo "No $images directory"
fi
timeout -k 2 10 kubectl --request-timeout=8s get nodes || true
timeout -k 2 10 kubectl --request-timeout=8s get pods -n "${NAMESPACE:-kubeflow}" || true
