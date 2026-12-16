#!/usr/bin/env bash
# Copyright 2026 The Kubeflow Authors
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail

if (( $# < 3 || $# > 4 )); then
  echo "Usage: $0 NAMESPACE API_DEPLOYMENT RECURRING_DEPLOYMENT [RELEASED_API_DEPLOYMENT]" >&2
  exit 2
fi

namespace="$1"
api_deployment="$2"
recurring_deployment="$3"
released_api_deployment="${4:-$api_deployment}"

if [[ ! "$namespace" =~ ^[a-z0-9][a-z0-9-]*$ ]]; then
  echo "Invalid installation namespace: $namespace" >&2
  exit 2
fi
for deployment in "$api_deployment" "$recurring_deployment" "$released_api_deployment"; do
  if [[ ! "$deployment" =~ ^[a-z0-9][a-z0-9.-]*$ ]]; then
    echo "Invalid Deployment name: $deployment" >&2
    exit 2
  fi
done

kube=(kubectl --request-timeout=30s)
service_account=$("${kube[@]}" -n "$namespace" get "deployment/$api_deployment" \
  -o 'jsonpath={.spec.template.spec.serviceAccountName}')
if [[ -z "$service_account" ]]; then
  echo "Deployment $namespace/$api_deployment must name its ServiceAccount" >&2
  exit 1
fi
"${kube[@]}" -n "$namespace" get "serviceaccount/$service_account" -o name >/dev/null

grant="mlmd-migration.$namespace.$api_deployment"
deployments=(--resource-name="$api_deployment" --resource-name="$recurring_deployment")
if [[ "$released_api_deployment" != "$api_deployment" && "$released_api_deployment" != "$recurring_deployment" ]]; then
  deployments+=(--resource-name="$released_api_deployment")
fi

"${kube[@]}" -n "$namespace" create role "$grant" --verb=get --resource=deployments.apps \
  "${deployments[@]}" --dry-run=client -o yaml
printf '%s\n' '---'
"${kube[@]}" -n "$namespace" create rolebinding "$grant" --role="$grant" \
  --serviceaccount="$namespace:$service_account" --dry-run=client -o yaml
printf '%s\n' '---'
"${kube[@]}" create clusterrole "$grant" --verb=list --resource=workflows.argoproj.io --dry-run=client -o yaml
printf '%s\n' '---'
"${kube[@]}" create clusterrolebinding "$grant" --clusterrole="$grant" \
  --serviceaccount="$namespace:$service_account" --dry-run=client -o yaml
