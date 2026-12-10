#!/usr/bin/env bash
# Copyright 2026 The Kubeflow Authors
# SPDX-License-Identifier: Apache-2.0

# The upgrade runner provides its cluster, binary, and evidence directory.
# shellcheck disable=SC2154

# Use two real HTTP authorities on the same ingress listener.
ingress_primary=http://primary.kfp.test/pipeline
ingress_alternate=http://alternate.kfp.test/pipeline
ingress_port=18879
service_probe_pods=(mlmd-probe-mesh mlmd-probe-plain)
service_probe_dir=/tmp/mlmd-probe

# Authenticate at ingress so the offline direct response cannot bypass the check.
install_upgrade_ingress_auth() {
  local issuer jwks token
  issuer=$(kubectl get --raw /.well-known/openid-configuration | jq -er '.issuer')
  jwks=$(kubectl get --raw /openid/v1/jwks | jq -ce 'select(.keys | length > 0)')
  jq -n --arg issuer "$issuer" --arg jwks "$jwks" '
    {apiVersion:"security.istio.io/v1", kind:"RequestAuthentication",
     metadata:{name:"mlmd-upgrade-auth",namespace:"istio-system"},
     spec:{selector:{matchLabels:{istio:"ingressgateway"}},
       jwtRules:[{issuer:$issuer, jwks:$jwks, audiences:["kfp-mlmd-maintenance-ci"]}]}}
  ' | kubectl apply -f -
  kubectl apply -f - <<'YAML'
apiVersion: security.istio.io/v1
kind: AuthorizationPolicy
metadata:
  name: mlmd-upgrade-auth
  namespace: istio-system
spec:
  selector:
    matchLabels:
      istio: ingressgateway
  action: DENY
  rules:
  - from:
    - source:
        notRequestPrincipals: ["*"]
    to:
    - operation:
        hosts: [primary.kfp.test, alternate.kfp.test]
YAML
  token=$("${kube[@]}" create token mlmd-ingress-test-client --audience=kfp-mlmd-maintenance-ci --duration=1h)
  cp "$root/ingress-anonymous.conf" "$root/ingress-curl.conf"
  printf 'header = "Authorization: Bearer %s"\n' "$token" >> "$root/ingress-curl.conf"
}

check_upgrade_ingress_anonymous() {
  local stage="$1" base_url="$2" host="${2#http://}" status deadline=$((SECONDS + 45))
  local response="$evidence/ingress-$stage-anonymous-${host%%/*}.txt"
  while (( SECONDS < deadline )); do
    if status=$(curl --disable --config "$root/ingress-anonymous.conf" --silent --max-time 5 \
        --output "$response" --write-out '%{http_code}' "$base_url/apis/v2beta1/runs") &&
        [[ "$status" == 403 ]] && grep -Fq 'RBAC: access denied' "$response"; then
      return 0
    fi
    sleep 1
  done
  echo "Expected ingress to deny an anonymous client at $base_url during $stage; got ${status:-no response}" >&2
  return 1
}

wait_for_service_probe() {
  local pod="$1" marker="$2" deadline=$((SECONDS + 35))
  until "${kube[@]}" --request-timeout=5s exec "$pod" -c "$pod" -- \
      test -f "$service_probe_dir/$marker" 2>/dev/null; do
    if (( SECONDS >= deadline )); then
      cat "$evidence/$pod.log" >&2
      echo "Service probe $pod did not reach $marker" >&2
      return 1
    fi
    sleep 1
  done
}

start_upgrade_service_probes() {
  local pod inject pod_json
  CGO_ENABLED=0 go build -o "$root/mlmd-service-probe" ./.github/resources/scripts/mlmd-service-probe
  for pod in "${service_probe_pods[@]}"; do
    inject=false
    if [[ "$pod" == mlmd-probe-mesh ]]; then inject=true; fi
    "${kube[@]}" run "$pod" --restart=Never --image=python:3.11.18-alpine3.23 \
      --labels="sidecar.istio.io/inject=$inject" --command -- sleep 900
    "${kube[@]}" wait --for=condition=Ready "pod/$pod" --timeout=120s
    pod_json=$("${kube[@]}" get "pod/$pod" -o json)
    # Istio can inject a native sidecar as a restartable init container.
    if ! jq -e --argjson inject "$inject" '
      (any(.spec.containers[]?; .name == "istio-proxy") or
       any(.spec.initContainers[]?; .name == "istio-proxy" and .restartPolicy == "Always"))
      == $inject
    ' <<< "$pod_json" >/dev/null; then
      echo "Service probe $pod expected Istio injection=$inject; observed containers:" >&2
      jq -c '{containers: [.spec.containers[]?.name],
              initContainers: [.spec.initContainers[]? | {name, restartPolicy}]}' <<< "$pod_json" >&2
      return 1
    fi
    "${kube[@]}" exec -i "$pod" -c "$pod" -- sh -c \
      "mkdir -p '$service_probe_dir' && cat > '$service_probe_dir/client' && chmod 700 '$service_probe_dir/client'" \
      < "$root/mlmd-service-probe"
    "${kube[@]}" exec "$pod" -c "$pod" -- "$service_probe_dir/client" \
      http://ml-pipeline:8888/apis/v2beta1/runs ml-pipeline:8887 "$service_probe_dir" \
      > "$evidence/$pod.log" 2>&1 &
    observers+=("$!")
    wait_for_service_probe "$pod" ready
  done
}

check_upgrade_ingress() {
  local stage="$1" base_url="$2" path="$3" expected="$4"
  shift 4
  local host="${base_url#http://}" status deadline=$((SECONDS + 45))
  local response="$evidence/ingress-$stage-${host%%/*}.json"
  while (( SECONDS < deadline )); do
    if status="$(curl --disable --config "$root/ingress-curl.conf" --silent --max-time 5 \
        --output "$response" --write-out '%{http_code}' "$@" "$base_url$path")" && [[ "$status" == "$expected" ]]; then
      if [[ "$status" == 200 ]] && jq -e '.runs | type == "array"' "$response" >/dev/null; then
        return 0
      fi
      if [[ "$status" == 503 ]] && jq -e '.code == 14 and .message == "Service down while migration underway"' "$response" >/dev/null; then
        return 0
      fi
      if [[ "$status" == 400 ]] && jq -e '.code == 3' "$response" >/dev/null; then
        return 0
      fi
    fi
    sleep 1
  done
  echo "Expected HTTP $expected for $base_url$path during $stage; got ${status:-no response}" >&2
  return 1
}

gate_offline_upgrade_ingress() {
  "${kube[@]}" patch virtualservice ml-pipeline-ui --type=json \
    --patch-file manifests/kustomize/components/mlmd-maintenance/istio-rest-patch.json
  "${kube[@]}" patch virtualservice ml-pipeline-ui --type=json \
    -p '[{"op":"add","path":"/spec/http/0/match/-","value":{"uri":{"exact":"/pipeline/k8s/pod/logs"}}}]'
}

run_upgrade_cutover() {
  PATH="$root/ingress-bin:$PATH" KFP_MLMD_MAINTENANCE_URL="$ingress_primary" \
    KFP_MLMD_MAINTENANCE_ALTERNATE_URLS="$ingress_alternate" \
    KFP_MLMD_MAINTENANCE_API_LOGS=true KFP_MLMD_MAINTENANCE_CURL_CONFIG="$root/ingress-curl.conf" \
    KFP_CI_MIGRATE_BINARY="$(realpath "$binary")" KFP_CI_DRAIN_BLOCKED="$evidence/ingress-drain-blocked.log" \
    timeout 120s bash backend/src/apiserver/migration/mlmd/cutover.sh \
    --available-disk-bytes="$available_disk_bytes" --mlmd-database-bytes="$mlmd_database_bytes"
}

prepare_upgrade_ingress() {
  mkdir -p "$root/ingress-bin"
  # Record a real drain refusal while forwarding every command to the release CLI.
  cat > "$root/ingress-bin/mlmd-migrate" <<'EOF'
#!/usr/bin/env bash
if [[ "$1" == --drain-check ]]; then
  output="$("$KFP_CI_MIGRATE_BINARY" "$@" 2>&1)" || {
    result=$?
    printf '%s\n' "$output" > "$KFP_CI_DRAIN_BLOCKED"
    printf '%s\n' "$output" >&2
    exit "$result"
  }
  printf '%s\n' "$output"
else
  exec "$KFP_CI_MIGRATE_BINARY" "$@"
fi
EOF
  chmod +x "$root/ingress-bin/mlmd-migrate"
  cat > "$root/ingress-anonymous.conf" <<EOF
noproxy = "primary.kfp.test,alternate.kfp.test"
connect-to = "primary.kfp.test:80:127.0.0.1:$ingress_port"
connect-to = "alternate.kfp.test:80:127.0.0.1:$ingress_port"
EOF
  "${kube[@]}" set env deployment/ml-pipeline-ui STREAM_LOGS_FROM_SERVER_API=true
  "${kube[@]}" rollout status deployment/ml-pipeline-ui --timeout=180s
  "${kube[@]}" apply -f .github/resources/manifests/mlmd-maintenance/ingress.yaml
  install_upgrade_ingress_auth
  port_forward service/istio-ingressgateway "$ingress_port:80" istio-system
  check_upgrade_ingress baseline "$ingress_primary" /apis/v2beta1/runs 200
  check_upgrade_ingress baseline "$ingress_alternate" /apis/v2beta1/runs 200
  check_upgrade_ingress_anonymous baseline "$ingress_primary"
  check_upgrade_ingress_anonymous baseline "$ingress_alternate"

  local before
  before=$("${kube[@]}" get deployment ml-pipeline -o jsonpath='{.metadata.generation}')
  if run_upgrade_cutover > "$evidence/ingress-uncovered-alternate.log" 2>&1; then
    echo 'Cutover accepted an alternate host outside the VirtualService that will serve the offline response' >&2
    return 1
  fi
  grep -Fq 'Cannot verify the normal Istio route' "$evidence/ingress-uncovered-alternate.log"
  [[ "$("${kube[@]}" get deployment ml-pipeline -o jsonpath='{.metadata.generation}')" == "$before" ]]

  "${kube[@]}" delete virtualservice mlmd-open-alternate
  "${kube[@]}" patch virtualservice ml-pipeline-ui --type=merge \
    -p '{"spec":{"hosts":["primary.kfp.test","alternate.kfp.test"]}}'
  local url
  for url in "$ingress_primary" "$ingress_alternate"; do
    check_upgrade_ingress drain-read "$url" /apis/v2beta1/runs 200
    # Malformed JSON exercises the legacy write route without submitting a run.
    check_upgrade_ingress drain-write "$url" /apis/v2beta1/runs 400 \
      --header 'Content-Type: application/json' --data '{'
  done
  start_upgrade_service_probes
}

wait_for_upgrade_drain_blocker() {
  local expected="$1" cutover_pid="$2" deadline=$((SECONDS + 45))
  until grep -Fq "$expected" "$evidence/ingress-drain-blocked.log" 2>/dev/null; do
    if (( SECONDS >= deadline )) || ! kill -0 "$cutover_pid" 2>/dev/null; then
      cat "$evidence/ingress-cutover.log" >&2
      echo "Cutover did not wait for the expected drain blocker: $expected" >&2
      return 1
    fi
    sleep 1
  done
}

verify_upgrade_drain() (
  local run="$1" workflow_name="$2" cutover_pid workflow_uid experiment
  local terminal_status="$root/drain-terminal-status.json"
  "${kube[@]}" get workflow "$workflow_name" -o json | jq -e '{status}' > "$terminal_status"
  workflow_uid=$("${kube[@]}" get workflow "$workflow_name" -o jsonpath='{.metadata.uid}')
  [[ "$run" =~ ^[[:xdigit:]-]{36}$ && "$workflow_uid" =~ ^[[:xdigit:]-]{36}$ ]]
  [[ "$(jq -r '.status.phase' "$terminal_status")" == Succeeded ]]

  # Keep the SQL run terminal so the drain check reaches the replayed Workflow.
  mysql_db mlpipeline -e "UPDATE run_details SET FinishedAtInSec=NULL,
    WorkflowRuntimeManifest=JSON_SET(WorkflowRuntimeManifest, '$.metadata.uid', '$workflow_uid') WHERE UUID='$run'"
  patch_upgrade_workflow_status "$workflow_name" '{"metadata":{"labels":{"pipeline/persistedFinalState":null}},"status":{"phase":"Running"}}'

  : > "$evidence/ingress-drain-blocked.log"
  run_upgrade_cutover > "$evidence/ingress-cutover.log" 2>&1 &
  cutover_pid=$!
  trap 'kill "$cutover_pid" 2>/dev/null || true; wait "$cutover_pid" 2>/dev/null || true' EXIT
  wait_for_upgrade_drain_blocker "Workflow kubeflow/$workflow_name is not terminal" "$cutover_pid"
  cp "$evidence/ingress-drain-blocked.log" "$evidence/ingress-drain-active-workflow.log"

  # A valid write must work while cutover is waiting. Remove the test experiment before backup.
  curl --disable --config "$root/ingress-curl.conf" --fail-with-body --silent --show-error --max-time 10 \
    --header 'Content-Type: application/json' --data '{"display_name":"maintenance-drain-write"}' \
    "$ingress_primary/apis/v2beta1/experiments" > "$evidence/ingress-drain-write.json"
  experiment=$(jq -er 'select(.display_name == "maintenance-drain-write") | .experiment_id' "$evidence/ingress-drain-write.json")
  [[ "$experiment" =~ ^[[:xdigit:]-]{36}$ ]]
  curl --disable --config "$root/ingress-curl.conf" --fail-with-body --silent --show-error --max-time 10 \
    --request DELETE "$ingress_primary/apis/v2beta1/experiments/$experiment" > /dev/null

  # Deliver the final report to the legacy internal API. Restoring Workflow status
  # alone leaves the SQL report missing and cannot release the cutover.
  patch_upgrade_workflow_status "$workflow_name" "$(cat "$terminal_status")"
  wait_for_upgrade_drain_blocker "Workflow kubeflow/$workflow_name has no stored terminal report" "$cutover_pid"
  [[ "$(mysql_db -N mlpipeline -e "SELECT FinishedAtInSec IS NULL FROM run_details WHERE UUID='$run'")" == 1 ]]
  "${kube[@]}" get workflow "$workflow_name" -o json | jq -Rs . > "$root/drain-report.json"
  curl --disable --fail-with-body --silent --show-error --max-time 20 -H 'Content-Type: application/json' \
    --data-binary "@$root/drain-report.json" http://127.0.0.1:18878/apis/v2beta1/workflows > "$evidence/ingress-final-report.json"
  [[ "$(mysql_db -N mlpipeline -e "SELECT UPPER(State)='SUCCEEDED' AND FinishedAtInSec>0 FROM run_details WHERE UUID='$run'")" == 1 ]]
  [[ "$("${kube[@]}" get workflow "$workflow_name" -o json | jq -r '.metadata.labels["pipeline/persistedFinalState"]')" == true ]]
  wait "$cutover_pid" || { cat "$evidence/ingress-cutover.log" >&2; return 1; }
  trap - EXIT
)

check_upgrade_ingress_offline() {
  local stage="$1" url
  for url in "$ingress_primary" "$ingress_alternate"; do
    check_upgrade_ingress "$stage" "$url" /apis/v2beta1/runs 503
    check_upgrade_ingress "$stage-logs" "$url" /k8s/pod/logs 503
    check_upgrade_ingress_anonymous "$stage" "$url"
  done
}

verify_upgrade_api_unavailable() {
  local proxy_output url pod
  "${kube[@]}" get pods -l app=ml-pipeline -o json > "$evidence/ingress-migration-api-pods.json"
  if [[ "$mode" == startup-only ]]; then
    jq -e '(.items | length) == 1 and all(.items[].status.conditions[]?; .type != "Ready" or .status != "True")' \
      "$evidence/ingress-migration-api-pods.json" >/dev/null
  else
    jq -e '.items | length == 0' "$evidence/ingress-migration-api-pods.json" >/dev/null
  fi
  "${kube[@]}" get endpointslices -l kubernetes.io/service-name=ml-pipeline -o json \
    > "$evidence/ingress-migration-endpoints.json"
  jq -e 'all(.items[] | (.endpoints // [])[]; .conditions.ready == false)' \
    "$evidence/ingress-migration-endpoints.json" >/dev/null
  if proxy_output=$(kubectl --request-timeout=5s get --raw \
      '/api/v1/namespaces/kubeflow/services/http:ml-pipeline:http/proxy/apis/v2/healthz' 2>&1); then
    echo 'The private API was reachable during migration' >&2
    return 1
  fi
  printf '%s\n' "$proxy_output" > "$evidence/ingress-migration-direct.log"
  grep -Fq 'no endpoints available for service' "$evidence/ingress-migration-direct.log"
  for pod in "${service_probe_pods[@]}"; do
    "${kube[@]}" exec "$pod" -c "$pod" -- touch "$service_probe_dir/offline"
  done
  for pod in "${service_probe_pods[@]}"; do
    wait_for_service_probe "$pod" checked
  done
  check_upgrade_ingress_offline migration-in-progress
  for url in "$ingress_primary" "$ingress_alternate"; do
    check_upgrade_ingress migration-in-progress-write "$url" /apis/v2beta1/runs 503 \
      --header 'Content-Type: application/json' --data '{'
  done
}

with_migration_offline_check() (
  local checkpoint=kfp-ci-offline-task-copy deadline waiting='' commands responses release_status migration_pid=''
  # Hold the first staging-table INSERT inside the real migrator, not before it starts.
  { task_staging_ddl; cat <<SQL
DELIMITER //
CREATE TRIGGER mlmd_ci_offline_checkpoint BEFORE INSERT ON tasks_migration_tmp
FOR EACH ROW
BEGIN
  IF @mlmd_ci_checked_offline IS NULL THEN
    IF COALESCE(GET_LOCK('$checkpoint', 90), 0) <> 1 THEN
      SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'offline checkpoint timed out';
    END IF;
    DO RELEASE_LOCK('$checkpoint');
    SET @mlmd_ci_checked_offline = 1;
  END IF;
END//
DELIMITER ;
SQL
  } | mysql_import mlpipeline

  coproc OFFLINE_LOCK {
    exec timeout -k 5s 155s "${mysql_exec[@]}" -i -- mysql --no-defaults "${mysql_connection[@]}" \
      --connect-timeout=5 --batch --skip-column-names --unbuffered mlpipeline
  }
  local lock_pid=$OFFLINE_LOCK_PID
  trap 'kill "$lock_pid" 2>/dev/null || true; wait "$lock_pid" 2>/dev/null || true;
    if [[ -n "$migration_pid" ]]; then kill "$migration_pid" 2>/dev/null || true; wait "$migration_pid" 2>/dev/null || true; fi;
    mysql_db mlpipeline -e "DROP TRIGGER IF EXISTS mlmd_ci_offline_checkpoint" >/dev/null || true' EXIT
  exec {commands}>&"${OFFLINE_LOCK[1]}" {responses}<&"${OFFLINE_LOCK[0]}"
  printf "SELECT GET_LOCK('%s', 0);\n" "$checkpoint" >&"$commands"
  read -r -t 10 release_status <&"$responses"
  [[ "$release_status" == 1 ]]

  "$@" &
  migration_pid=$!
  local pending_lock="SELECT OWNER_THREAD_ID FROM performance_schema.metadata_locks
    WHERE OBJECT_TYPE='USER LEVEL LOCK' AND OBJECT_NAME='$checkpoint' AND LOCK_STATUS='PENDING'"
  deadline=$((SECONDS + 75))
  while (( SECONDS < deadline )); do
    waiting=$(mysql_db -N mlpipeline -e "$pending_lock")
    [[ -z "$waiting" ]] || break
    kill -0 "$migration_pid" 2>/dev/null || break
    sleep 1
  done
  if [[ ! "$waiting" =~ ^[0-9]+$ ]]; then
    echo 'The migrator did not reach the task-copy checkpoint' >&2
    return 1
  fi
  printf '%s\n' "$waiting" > "$evidence/ingress-migration-waiting-thread.txt"
  verify_upgrade_api_unavailable
  [[ "$(mysql_db -N mlpipeline -e "$pending_lock")" == "$waiting" ]]

  printf "SELECT RELEASE_LOCK('%s');\nquit\n" "$checkpoint" >&"$commands"
  read -r -t 10 release_status <&"$responses"
  [[ "$release_status" == 1 ]]
  wait "$lock_pid"
  wait "$migration_pid"
  migration_pid=''
  mysql_db mlpipeline -e 'DROP TRIGGER mlmd_ci_offline_checkpoint'
  trap - EXIT
)

reopen_upgrade_ingress() {
  local stage="$1" url
  "${kube[@]}" patch virtualservice ml-pipeline-ui --type=json \
    -p '[{"op":"test","path":"/spec/http/0/name","value":"mlmd-maintenance"},{"op":"remove","path":"/spec/http/0"}]'
  for url in "$ingress_primary" "$ingress_alternate"; do
    check_upgrade_ingress "$stage" "$url" /apis/v2beta1/runs 200
    check_upgrade_ingress_anonymous "$stage" "$url"
  done
}
