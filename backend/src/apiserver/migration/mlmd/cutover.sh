#!/usr/bin/env bash
# Fence the released API writers before either MLMD migration entry point runs.
set -euo pipefail

mlmd-migrate --check-release-eligibility

: "${KFP_MLMD_MYSQL_DSN:?set the KFP MySQL DSN for the drain checks}"
: "${KFP_MLMD_MAINTENANCE_URL:?set the public maintenance URL returning HTTP 503}"

namespace="${KFP_MLMD_NAMESPACE:-kubeflow}"
api_deployment="${KFP_MLMD_API_DEPLOYMENT:-ml-pipeline}"
recurring_deployment="${KFP_MLMD_RECURRING_DEPLOYMENT:-ml-pipeline-scheduledworkflow}"

cli_args=()
while (( $# )); do
  option="${1%%=*}"
  case "$option" in
    -namespace|--namespace|-deployment|--deployment|-recurring-deployment|--recurring-deployment)
      if [[ "$1" == *=* ]]; then
        value="${1#*=}"
      else
        value="${2:?missing value for $option}"
        shift
      fi
      if [[ -z "$value" || "$value" == -* ]]; then
        echo "Invalid value for $option" >&2
        exit 1
      fi
      case "$option" in
        -namespace|--namespace) namespace="$value" ;;
        -deployment|--deployment) api_deployment="$value" ;;
        -recurring-deployment|--recurring-deployment) recurring_deployment="$value" ;;
      esac
      ;;
    *) cli_args+=("$1") ;;
  esac
  shift
done
# Bash 3.2 treats an empty array as unset under nounset.
cli_args=(--namespace="$namespace" --deployment="$api_deployment" --recurring-deployment="$recurring_deployment" ${cli_args[@]+"${cli_args[@]}"})

response_file="$(mktemp)"
trap 'rm -f "$response_file"' EXIT
status="$(curl --silent --show-error --max-time 30 --output "$response_file" --write-out '%{http_code}' "${KFP_MLMD_MAINTENANCE_URL%/}/apis/v2/runs")"
if [[ "$status" != "503" ]] || ! grep -qi 'maintenance' "$response_file"; then
  echo 'Public API maintenance gate is not returning HTTP 503 with a maintenance message; leave old writers running.' >&2
  exit 1
fi

kubectl -n "$namespace" scale "deployment/$recurring_deployment" --replicas=0
mlmd-migrate --wait-for-deployment-pods --namespace="$namespace" --deployment="$recurring_deployment"

# Keep old API reporting available until all runs and Workflows are terminal.
drain_deadline=$((SECONDS + 3600))
while ! drain_result="$(mlmd-migrate --drain-check "${cli_args[@]}" 2>&1)"; do
  case "$drain_result" in
    *'lacks a stored terminal report'*|*'has no stored terminal report'*|*'is not terminal'*) ;;
    *) echo "$drain_result" >&2; exit 1 ;;
  esac
  if (( SECONDS >= drain_deadline )); then
    echo 'Timed out waiting for terminal run and Workflow reports; postpone migration.' >&2
    exit 1
  fi
  sleep 10
done
echo "$drain_result"
mlmd-migrate validate "${cli_args[@]}"

kubectl -n "$namespace" scale "deployment/$api_deployment" --replicas=0
mlmd-migrate --wait-for-deployment-pods --namespace="$namespace" --deployment="$api_deployment"

echo 'Deployments are scaled down. Keep maintenance in place, verify the old processes stopped, establish the database writer fence, then run mlmd-migrate --gate-only.'
