#!/usr/bin/env bash
# Drain and stop the legacy API so the operator can fence its database writers.
set -euo pipefail

# Check the release before touching any workloads.
mlmd-migrate --check-release-eligibility

: "${KFP_MLMD_MYSQL_DSN:?set the KFP MySQL DSN for the drain checks}"
: "${KFP_MLMD_MAINTENANCE_URL:?set the public KFP API base URL}"
if ! command -v jq >/dev/null; then
  echo 'Install jq to verify the public API maintenance response.' >&2
  exit 1
fi

namespace="${KFP_MLMD_NAMESPACE:-kubeflow}"
api_deployment="${KFP_MLMD_API_DEPLOYMENT:-ml-pipeline}"
recurring_deployment="${KFP_MLMD_RECURRING_DEPLOYMENT:-ml-pipeline-scheduledworkflow}"

# Resolve shared deployment flags for kubectl and pass all other flags to mlmd-migrate.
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

# Load method/path pairs from Swagger and the inventory of routes outside Swagger.
script_dir="$(dirname "${BASH_SOURCE[0]}")"
swagger="$script_dir/../../../../api/v2/swagger/kfp_api_single_file.swagger.json"
gateway_patch="$script_dir/../../../../../manifests/kustomize/components/mlmd-maintenance/istio-rest-patch.json"
if ! api_routes="$(jq -er --rawfile supplemental "$script_dir/maintenance-http-routes.txt" \
    -f "$script_dir/maintenance-http-routes.jq" "$swagger")"; then
  echo 'Unable to load the public API maintenance routes. Check the Swagger and supplemental route inventory before proceeding.' >&2
  exit 1
fi

response_file="$(mktemp)"
trap 'rm -f "$response_file"' EXIT
# Use the operator's explicit gateway credentials when required.
curl_config=()
if [[ -n "${KFP_MLMD_MAINTENANCE_CURL_CONFIG:-}" ]]; then
  curl_config=(--config "$KFP_MLMD_MAINTENANCE_CURL_CONFIG")
fi
api_logs="${KFP_MLMD_MAINTENANCE_API_LOGS:-false}"
case "$api_logs" in
  true|false) ;;
  *) echo 'Set KFP_MLMD_MAINTENANCE_API_LOGS to true or false.' >&2; exit 1 ;;
esac
public_urls=("${KFP_MLMD_MAINTENANCE_URL%/}")
alternate_hosts=()
while IFS= read -r url; do
  [[ -n "$url" ]] || continue
  # The shipped rule handles /pipeline. Alternate DNS hosts must share that rule.
  if [[ "$url" =~ ^https?://([A-Za-z0-9.-]+)(:[0-9]+)?/pipeline/?$ ]]; then
    public_urls+=("${url%/}")
    alternate_hosts+=("${BASH_REMATCH[1]}")
  else
    echo 'Alternate maintenance URLs must use HTTP or HTTPS and end in /pipeline.' >&2
    exit 1
  fi
done <<< "${KFP_MLMD_MAINTENANCE_ALTERNATE_URLS:-}"
alternate_hosts_json="$(jq -cn --args '$ARGS.positional' -- ${alternate_hosts[@]+"${alternate_hosts[@]}"})"

# Prepare the patch now and apply it only after shutdown.
offline_patch="$(jq -ce --argjson logs "$api_logs" '
  if $logs then map(if .op == "add" and .path == "/spec/http/0"
    then .value.match += [{uri:{exact:"/pipeline/k8s/pod/logs"}}] else . end) else . end
' "$gateway_patch")"
if [[ "$api_logs" == true ]]; then api_routes+=$'\nGET\t/k8s/pod/logs'; fi

# Check that the normal public route can accept the offline patch on all declared hosts.
verify_gateway_ready() {
  if ! kubectl --request-timeout=30s -n "$namespace" get virtualservice.networking.istio.io ml-pipeline-ui -o json |
      jq -e --argjson patch "$offline_patch" --argjson hosts "$alternate_hosts_json" '
        .spec as $spec
        | ($patch[] | select(.op == "test" and .path == "/spec/http/0/match/0/uri/prefix") | .value) as $prefix
        | $spec.http[0].match[0].uri.prefix == $prefix
        and all($spec.http[]; .name != "mlmd-maintenance")
        and all($hosts[]; . as $host | ($spec.hosts | index($host)) != null)
      ' >/dev/null; then
    echo 'Cannot verify the normal Istio route. Check the /pipeline route and alternate hosts on ml-pipeline-ui.' >&2
    exit 1
  fi
}

# Check the HTTP status and JSON contract for the current phase on every public host.
check_public_response() {
  local expected_status="$1" body_check="$2" method="$3" path="$4" status url
  shift 4
  for url in "${public_urls[@]}"; do
    if ! status="$(curl --disable ${curl_config[@]+"${curl_config[@]}"} \
        --silent --show-error --max-time 30 --request "$method" "$@" \
        --output "$response_file" --write-out '%{http_code}' "$url$path")" ||
        [[ "$status" != "$expected_status" ]] ||
        ! jq -es "length == 1 and (.[0] | $body_check)" "$response_file" >/dev/null 2>&1; then
      printf 'Public API is not returning HTTP %s with the expected JSON for %s %s at %s. Check the gateway before proceeding.\n' "$expected_status" "$method" "$path" "$url" >&2
      exit 1
    fi
  done
}

# Verify that public traffic still reaches the legacy API during drain.
verify_gateway_ready
legacy_runs_path=/apis/v2beta1/runs
if [[ -n "${KFP_MLMD_SOURCE_RUN_NAMESPACE:-}" ]]; then
  legacy_runs_path+="?namespace=$(jq -nr --arg namespace "$KFP_MLMD_SOURCE_RUN_NAMESPACE" '$namespace | @uri')"
fi
check_public_response 200 'type == "object" and (.runs == null or (.runs | type == "array"))' GET "$legacy_runs_path"

# Require a capacity estimate or an explicit waiver before changing workloads.
capacity_report="$(mlmd-migrate check-cutover-capacity "${cli_args[@]}")"
if ! jq -es 'length == 1 and (.[0] | .disk_capacity_skipped == true or
    ((.available_bytes | numbers > 0) and (.mlmd_database_bytes | numbers > 0)))' <<< "$capacity_report" >/dev/null; then
  echo 'The migration CLI did not return a successful cutover capacity report.' >&2
  exit 1
fi

# Stop scheduled submissions and wait for the scheduler's Pods to terminate.
kubectl -n "$namespace" scale "deployment/$recurring_deployment" --replicas=0
mlmd-migrate --wait-for-deployment-pods --namespace="$namespace" --deployment="$recurring_deployment"

# Wait for terminal runs and Workflows with stored final reports.
drain_deadline=$((SECONDS + 3600))
while ! drain_result="$(mlmd-migrate --drain-check "${cli_args[@]}" 2>&1)"; do
  # Retry active work or pending reports. Surface other failures immediately.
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

# Recheck the drain and verify source connectivity and schema before shutdown.
mlmd-migrate validate "${cli_args[@]}"
verify_gateway_ready

# Stop the legacy API and wait for its Pods to terminate.
kubectl -n "$namespace" scale "deployment/$api_deployment" --replicas=0
mlmd-migrate --wait-for-deployment-pods --namespace="$namespace" --deployment="$api_deployment"

# Publish the offline response only after the legacy API Pods have terminated.
kubectl --request-timeout=30s -n "$namespace" patch virtualservice.networking.istio.io ml-pipeline-ui \
  --type=json -p "$offline_patch"

# Wait for ingress to observe the switch before probing every method and path.
offline_response='.code == 14 and .message == "Service down while migration underway"'
gateway_deadline=$((SECONDS + 45))
until (check_public_response 503 "$offline_response" GET /apis/v2beta1/runs) > /dev/null 2>&1; do
  if (( SECONDS >= gateway_deadline )); then
    check_public_response 503 "$offline_response" GET /apis/v2beta1/runs
  fi
  sleep 1
done
while IFS=$'\t' read -r method path; do
  case "$method" in
    POST|PATCH|PUT) check_public_response 503 "$offline_response" "$method" "$path" --header 'Content-Type: application/json' --data '{' ;;
    *) check_public_response 503 "$offline_response" "$method" "$path" ;;
  esac
done <<< "$api_routes"

echo 'Deployments are scaled down. Keep maintenance in place, verify the old processes stopped, establish the database writer fence, then run mlmd-migrate --gate-only.'
