#!/usr/bin/env bash
# Copyright 2026 The Kubeflow Authors
# SPDX-License-Identifier: Apache-2.0

# Only a first install in a disposable Actions cluster can opt into recovery.
# In particular, never renew this permission when the deploy action retries.
new_ci_mysql_context() {
  local context claim
  [[ ${GITHUB_ACTIONS:-} == true ]] || return 1
  context=$(kubectl config current-context) || return 1
  [[ $context == kind-kfp || $context == kind-kfp-mlmd-upgrade ]] || return 1
  claim=$(kubectl --context "$context" -n kubeflow get pvc mysql-pv-claim \
    --ignore-not-found --request-timeout=10s -o name) || return 1
  [[ -z $claim ]] || return 1
  echo "$context"
}

# MySQL refuses to initialize twice in a partially populated directory.
# Keep the original files. Recreate the Pod with a fresh subdirectory on
# the same claim, only on the exact unmodified fixture we inspected.
retry_ci_mysql_init() {
  local context=$1 patch
  local kube=(kubectl --context "$context" -n kubeflow)
  patch=$("${kube[@]}" get deployment mysql -o json --request-timeout=10s | jq -er '
    .spec.template.spec as $pod |
    select(.metadata.uid and .metadata.resourceVersion and .spec.strategy.type == "Recreate" and
      $pod.containers[0].name == "mysql" and
      $pod.volumes[0].persistentVolumeClaim.claimName == "mysql-pv-claim" and
      $pod.volumes[0].name == $pod.containers[0].volumeMounts[0].name and
      $pod.containers[0].volumeMounts[0].mountPath == "/var/lib/mysql" and
      ($pod.containers[0].volumeMounts[0] | has("subPath") or has("subPathExpr") | not)) |
    [{op:"test", path:"/metadata/resourceVersion", value:.metadata.resourceVersion},
     {op:"add", path:"/spec/template/spec/containers/0/volumeMounts/0/subPath",
      value:("ci-retry-" + .metadata.uid)}]') || return 1
  echo "::warning::MySQL initialization blocked by MY-010457. Retrying once on a fresh CI subdirectory."
  "${kube[@]}" patch deployment mysql --request-timeout=15s --type=json -p "$patch" || return 1
  "${kube[@]}" rollout status deployment/mysql --timeout=120s
}

# Both standalone fixtures use the mysql container and an empty root
# password. Keep the in-pod client on TCP even if the container uses a socket.
mysql_connection=(--protocol=TCP --host=127.0.0.1 --port=3306 --user=root)

wait_for_mysql_tcp() {
  local namespace="$1" target="$2" wait_seconds="$3" result deadline
  local bootstrap=${4:-} previous current first_error=""
  deadline=$((SECONDS + wait_seconds))
  while (( SECONDS < deadline )); do
    if result=$(timeout -k 2s 8s kubectl -n "$namespace" exec "$target" -c mysql -- mysql --no-defaults "${mysql_connection[@]}" \
      --connect-timeout=3 -N -e 'SELECT 1' 2>&1) && [[ "$result" == 1 ]]; then
      printf 'MySQL TCP query ready on %s (container mysql)\n' "$target"
      return
    fi
    printf 'Waiting for MySQL in %s: %s\n' "$target" "$result" >&2
    if [[ -n $bootstrap ]]; then
      local logs=(kubectl --context "$bootstrap" -n "$namespace" logs "$target" -c mysql
        --tail=150 --pod-running-timeout=2s --request-timeout=5s)
      # The runtime can discard the previous log during backoff. The current
      # terminated container may be the only one with the initialization error.
      previous=$("${logs[@]}" --previous 2>/dev/null) || previous=""
      current=$("${logs[@]}" 2>/dev/null) || current=""
      # Surface the first observed error code before a restart replaces it.
      # Avoid echoing arbitrary database output into the workflow log.
      if [[ -z $first_error && "$previous$current" =~ \[ERROR\][[:space:]]+\[(MY-[0-9]+)\] ]]; then
        first_error=${BASH_REMATCH[1]}
        echo "First observed MySQL startup error: $first_error" >&2
      fi
      if [[ "$previous" == *'[ERROR] [MY-010457]'* || "$current" == *'[ERROR] [MY-010457]'* ]]; then
        retry_ci_mysql_init "$bootstrap" || return 1
        bootstrap=""
      fi
    fi
    sleep 2
  done
  echo "MySQL did not accept the TCP readiness query within $wait_seconds seconds" >&2
  return 1
}
