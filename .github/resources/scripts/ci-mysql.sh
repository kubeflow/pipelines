#!/usr/bin/env bash
# Copyright 2026 The Kubeflow Authors
# SPDX-License-Identifier: Apache-2.0

# Only a first install in a disposable Actions cluster can opt into recovery.
# In particular, never renew this permission when the deploy action retries.
new_ci_mysql_context() {
  local namespace=${1:-kubeflow} context claim
  [[ ${GITHUB_ACTIONS:-} == true ]] || return 1
  context=$(kubectl config current-context) || return 1
  [[ $context == kind-kfp || $context == kind-kfp-mlmd-upgrade ]] || return 1
  claim=$(kubectl --context "$context" -n "$namespace" get pvc mysql-pv-claim \
    --ignore-not-found --request-timeout=10s -o name) || return 1
  [[ -z $claim ]] || return 1
  echo "$context"
}

# MySQL refuses to initialize twice in a partially populated directory.
# Keep the original files. Recreate the Pod with a fresh subdirectory on
# the same claim, only on the exact unmodified fixture we inspected.
retry_ci_mysql_init() {
  local context=$1 namespace=$2 patch
  local kube=(kubectl --context "$context" -n "$namespace")
  patch=$("${kube[@]}" get deployment mysql -o json --request-timeout=10s | jq -er '
    .spec.template.spec as $pod |
    select(.metadata.uid and .metadata.generation and .spec.strategy.type == "Recreate" and
      $pod.containers[0].name == "mysql" and
      $pod.volumes[0].persistentVolumeClaim.claimName == "mysql-pv-claim" and
      $pod.volumes[0].name == $pod.containers[0].volumeMounts[0].name and
      $pod.containers[0].volumeMounts[0].mountPath == "/var/lib/mysql" and
      ($pod.containers[0].volumeMounts[0] | has("subPath") or has("subPathExpr") | not)) |
    [{op:"test", path:"/metadata/uid", value:.metadata.uid},
     {op:"test", path:"/metadata/generation", value:.metadata.generation},
     {op:"add", path:"/spec/template/spec/containers/0/volumeMounts/0/subPath",
      value:("ci-retry-" + .metadata.uid)}]') || return 1
  echo "::warning::MySQL initialization blocked by MY-010457. Retrying once on a fresh CI subdirectory."
  "${kube[@]}" patch deployment mysql --request-timeout=15s --type=json -p "$patch"
}

# Print diagnostics on stderr and return the codes seen on this attempt.
mysql_abort_codes() {
  local reported=$1 log line code
  shift
  # Report distinct codes only for the container that aborted. MY-010338
  # (missing error-message file) is also emitted by healthy fixtures.
  for log in "$@"; do
    [[ $log == *'[ERROR] [MY-010119]'* ]] || continue
    while IFS= read -r line; do
      [[ $line =~ \[ERROR\][[:space:]]+\[(MY-[0-9]+)\] ]] || continue
      code=${BASH_REMATCH[1]}
      [[ $code != MY-010338 && $reported != *" $code "* ]] || continue
      reported+="$code "
      echo "MySQL startup aborted with error code: $code" >&2
    done <<< "$log"
  done
  printf '%s' "$reported"
}

# Both standalone fixtures use the mysql container and an empty root
# password. Keep the in-pod client on TCP even if the container uses a socket.
mysql_connection=(--protocol=TCP --host=127.0.0.1 --port=3306 --user=root)

wait_for_mysql_tcp() {
  local namespace="$1" target="$2" wait_seconds="$3" result deadline
  local retry_allowed=yes timeout_context=""
  local bootstrap=${4:-} previous current reported=" "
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
      reported=$(mysql_abort_codes "$reported" "$previous" "$current")
      if [[ $retry_allowed == yes ]] && [[ "$previous" == *'[ERROR] [MY-010457]'* || "$current" == *'[ERROR] [MY-010457]'* ]]; then
        retry_ci_mysql_init "$bootstrap" "$namespace" || return 1
        retry_allowed=no
        reported=" "
        if ! kubectl --context "$bootstrap" -n "$namespace" rollout status deployment/mysql --timeout=120s; then
          # Capture replacement diagnostics even when readiness never succeeds.
          previous=$("${logs[@]}" --previous 2>/dev/null) || previous=""
          current=$("${logs[@]}" 2>/dev/null) || current=""
          mysql_abort_codes "$reported" "$previous" "$current" >/dev/null
          return 1
        fi
        timeout_context=" after recovery"
        deadline=$((SECONDS + wait_seconds))
        continue
      fi
    fi
    sleep 2
  done
  echo "MySQL did not accept the TCP readiness query within $wait_seconds seconds$timeout_context" >&2
  return 1
}
