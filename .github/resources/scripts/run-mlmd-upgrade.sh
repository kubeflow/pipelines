#!/usr/bin/env bash
# Copyright 2026 The Kubeflow Authors
# SPDX-License-Identifier: Apache-2.0

# Exercise a fenced upgrade from the paired KFP and MLMD release dump.
set -euo pipefail

if [[ $# -ne 4 ]]; then
  echo 'Usage: run-mlmd-upgrade.sh <cli-first|startup-only> <rehearsal-api-image> <rehearsal-cli> <evidence-dir>' >&2
  exit 2
fi
mode="${1:?expected cli-first or startup-only}"
case "$mode" in
  cli-first|startup-only) ;;
  *) echo "Unknown upgrade mode: $mode" >&2; exit 2 ;;
esac
image="${2:?expected Kind-loaded rehearsal API server image}"
binary="${3:?expected rehearsal migration CLI}"
evidence="${4:?expected verification evidence directory}"
scale_executions="${MLMD_UPGRADE_SCALE_EXECUTIONS:-}"
scenario="${MLMD_UPGRADE_SCENARIO:-clean}"
test_ingress="${MLMD_UPGRADE_TEST_INGRESS:-false}"
case "$scenario" in
  clean) ;;
  resume)
    [[ -n "$scale_executions" ]] || { echo 'Resume measurements require a scale fixture' >&2; exit 2; }
    ;;
  *) echo "Unknown upgrade scenario: $scenario" >&2; exit 2 ;;
esac
if [[ -n "$scale_executions" ]]; then
  case "$scale_executions" in
    1000|10000|100000) ;;
    *) echo 'Scale executions must be 1000, 10000, or 100000' >&2; exit 2 ;;
  esac
  if [[ -e "$evidence/candidate.json" ]]; then
    echo "Choose a fresh scale evidence directory; $evidence already contains an upgrade run" >&2
    exit 2
  fi
fi
rollout_timeout_seconds=300
if [[ -n "$scale_executions" && "$mode" == startup-only ]]; then
  rollout_timeout_seconds=4200
fi
"$binary" --check-release-eligibility
mkdir -p "$evidence"
jq -n --arg mode "$mode" --arg scenario "$scenario" --arg checkout "$(git rev-parse HEAD)" \
  --arg image "$image" --arg pr_head "${UPGRADE_PR_HEAD:-}" '{$mode, $scenario, $checkout, $image, $pr_head}' > "$evidence/candidate.json"
fixture=backend/src/apiserver/migration/mlmd/testdata/release_218
writer_fence=backend/src/apiserver/migration/mlmd/writer-fence.sql
root="$(mktemp -d)"
migration_rbac="$root/migration-rbac.yaml"
migration_rbac_needs_cleanup=false
context="kind-${CLUSTER_NAME:-kfp-mlmd-upgrade}"
kubectl config view --minify --flatten --raw --context "$context" > "$root/kubeconfig"
export KUBECONFIG="$root/kubeconfig"
# On ARC runners client-go otherwise prefers the runner pod's service account.
unset KUBERNETES_SERVICE_HOST KUBERNETES_SERVICE_PORT
kube=(kubectl -n kubeflow)
forwards=()
observers=()
ddl_capture_since=''
revoke_migration_rbac() {
  if [[ "$migration_rbac_needs_cleanup" == true ]]; then
    kubectl --request-timeout=30s delete --ignore-not-found -f "$migration_rbac" || return
    migration_rbac_needs_cleanup=false
  fi
}
stop_scale_observers() {
  for pid in "${observers[@]}"; do kill "$pid" 2>/dev/null || true; done
  for pid in "${observers[@]}"; do wait "$pid" 2>/dev/null || true; done
  observers=()
}
cleanup() {
  stop_scale_observers
  revoke_migration_rbac || echo 'Could not revoke the temporary migration RBAC' >&2
  if [[ -n "$ddl_capture_since" ]]; then
    finish_startup_ddl_capture || true
  fi
  for pid in "${forwards[@]}"; do kill "$pid" 2>/dev/null || true; done
  rm -f -- "$root/kubeconfig"
}
trap cleanup EXIT

"${kube[@]}" get deployment ml-pipeline -o json | python3 -c '
import json, sys
deployment = json.load(sys.stdin)
deployment.pop("status", None)
deployment["metadata"] = {"name": "ml-pipeline", "namespace": "kubeflow"}
deployment["spec"]["replicas"] = 1
json.dump(deployment, sys.stdout)
' > "$root/legacy-api.json"

deployment_selector() {
  "${kube[@]}" --request-timeout=20s get deployment "$1" -o json |
    jq -er '.spec.selector.matchLabels | to_entries | map(.key+"="+.value) | join(",") | select(length > 0)'
}

scale_down() {
  local deployment="$1" selector pods node uid
  shift
  selector=$(deployment_selector "$deployment")
  pods=$("${kube[@]}" get pods -l "$selector" -o json |
    jq -r '.items[] | select(.spec.nodeName != null) | [.spec.nodeName, .metadata.uid] | @tsv')
  if (( $# )); then
    "$@"
  else
    "${kube[@]}" scale deployment "$deployment" --replicas=0
  fi
  "${kube[@]}" rollout status "deployment/$deployment" --timeout=120s
  if [[ -n "$("${kube[@]}" get pods -l "$selector" -o name)" ]]; then
    "${kube[@]}" wait --for=delete pods -l "$selector" --timeout=120s
  fi
  while IFS=$'\t' read -r node uid; do
    [[ -n "$uid" ]] || continue
    docker exec "$node" crictl ps -o json |
      jq -e --arg uid "$uid" 'all(.containers[]; .labels["io.kubernetes.pod.uid"] != $uid)' >/dev/null
  done <<< "$pods"
}

port_forward() {
  local resource="$1" mapping="$2" namespace="${3:-kubeflow}"
  local log="$root/${resource#*/}.forward"
  kubectl -n "$namespace" port-forward "$resource" "$mapping" > "$log" 2>&1 &
  local pid=$!
  forwards+=("$pid")
  for _ in {1..30}; do
    if grep -q 'Forwarding from 127.0.0.1:' "$log"; then return; fi
    if ! kill -0 "$pid" 2>/dev/null; then break; fi
    sleep 1
  done
  cat "$log" >&2
  return 1
}

stop_last_forward() {
  local pid="${forwards[-1]}"
  kill "$pid" 2>/dev/null || true
  wait "$pid" 2>/dev/null || true
  unset 'forwards[-1]'
}

verify_api() {
  local stage="$1"
  shift
  python3 .github/resources/scripts/verify_mlmd_upgrade.py history http://127.0.0.1:18888 "$fixture" "$@" 2>&1 |
    tee "$evidence/$stage.log"
}

scale_script=.github/resources/scripts/mlmd_upgrade_scale.py
mark_scale() {
  if [[ -n "$scale_executions" ]]; then
    python3 "$scale_script" mark "$1" >> "$evidence/scale-timeline.jsonl"
  fi
}

start_scale_observers() {
  local proxy datadir tmpdir
  kubectl proxy --port=0 > "$root/proxy.log" 2>&1 &
  observers+=("$!")
  for _ in {1..20}; do
    proxy=$(sed -n 's/^Starting to serve on /http:\/\//p' "$root/proxy.log")
    [[ -z "$proxy" ]] || break
    sleep 1
  done
  [[ -n "$proxy" ]] || { cat "$root/proxy.log"; return 1; }
  IFS=$'\t' read -r datadir tmpdir < <(mysql_db -N -e 'SELECT @@datadir, @@tmpdir')
  python3 "$scale_script" resources "$proxy" "$mysql_pod" "$datadir" "$tmpdir" > "$evidence/resources.jsonl" &
  observers+=("$!")
  python3 "$scale_script" probe "$proxy" "$run_id" "$root" > "$evidence/api-probes.jsonl" &
  observers+=("$!")
  for _ in {1..30}; do
    if [[ -f "$root/baseline" ]] && grep -Fq "$mysql_pod/mysql" "$evidence/resources.jsonl"; then return; fi
    sleep 1
  done
  echo 'Scale observers did not establish an API and disk baseline' >&2
  return 1
}

table_ids() {
  mysql_db -N -e "SELECT NAME, TABLE_ID FROM information_schema.INNODB_TABLES
    WHERE NAME LIKE 'mlpipeline/%' ORDER BY NAME"
}

# shellcheck source=.github/resources/scripts/mlmd-upgrade-helpers.sh
source .github/resources/scripts/mlmd-upgrade-helpers.sh
wait_for_upgrade_mysql kubeflow > "$evidence/mysql-ready.log" 2>&1
cat "$evidence/mysql-ready.log"

receipt_snapshot() {
  mysql_db -N mlpipeline -e "
    SELECT TABLE_ID FROM information_schema.INNODB_TABLES WHERE NAME=CONCAT(DATABASE(), '/transfer_receipts');
    SHOW CREATE TABLE transfer_receipts;
    SELECT * FROM transfer_receipts ORDER BY \`Key\`;"
}

# Capture statements issued by both the CLI and GORM on the disposable server.
start_startup_ddl_capture() {
  [[ "$(mysql_db -N -e 'SELECT @@GLOBAL.general_log')" == 0 ]]
  previous_log_output=$(mysql_db -N -e 'SELECT @@GLOBAL.log_output')
  [[ "$previous_log_output" =~ ^[A-Z,]+$ ]]
  ddl_capture_since=$(mysql_db -N -e 'SELECT NOW(6)')
  mysql_db -e 'SET GLOBAL log_output="TABLE"; SET GLOBAL general_log=ON'
}

finish_startup_ddl_capture() {
  mysql_db -e "SET GLOBAL general_log=OFF; SET GLOBAL log_output='$previous_log_output'" || return
  mysql_db -N -e "SELECT event_time, argument FROM mysql.general_log
    WHERE event_time >= '$ddl_capture_since' AND command_type IN ('Query', 'Execute')
      AND CONVERT(argument USING utf8mb4) REGEXP '^[[:space:]]*(ALTER|CREATE|DROP|RENAME|TRUNCATE)[[:space:]]+(TABLE|INDEX|UNIQUE[[:space:]]+INDEX|TEMPORARY[[:space:]]+TABLE)[[:space:]]'
    ORDER BY event_time" > "$evidence/startup-ddl.tsv" || return
  ddl_capture_since=''
}

scale_down ml-pipeline-scheduledworkflow
# Controllers must stay stopped while the captured Workflow resources are replayed.
scale_down workflow-controller
scale_down ml-pipeline-persistenceagent
scale_down metadata-writer
scale_down ml-pipeline
scale_down metadata-grpc-deployment
mysql_import < "$fixture/source.sql"
mysql_db -e "CREATE USER 'kfp_legacy_cutover'@'%'; GRANT ALL ON mlpipeline.* TO 'kfp_legacy_cutover'@'%'"
"${kube[@]}" set env deployment/ml-pipeline DBCONFIG_USER=kfp_legacy_cutover DBCONFIG_MYSQLCONFIG_USER=kfp_legacy_cutover
mysql_db mlpipeline -e "INSERT INTO transfer_receipts (\`Key\`, Source, Namespace, Kind, SourceID, TargetID, Digest, NamePrefix)
  VALUES ('fixture-receipt', '11111111-2222-4333-8444-555555555555', 'kubeflow', 'run', 'source', 'target', 'digest', 'released-')"
receipt_snapshot > "$evidence/transfer-receipts-before.tsv"
kubectl wait crd/workflows.argoproj.io --for=condition=Established --timeout=60s
jq -c '.items[] | {
  apiVersion, kind, metadata: {name: .metadata.name, labels: .metadata.labels},
  spec, status
}' "$fixture/workflows.json" | while IFS= read -r workflow; do
  name=$(jq -r '.metadata.name' <<< "$workflow")
  phase=$(jq -r '.status.phase' <<< "$workflow")
  "${kube[@]}" create -f - <<< "$workflow"
  actual=$("${kube[@]}" get workflow "$name" -o jsonpath='{.status.phase}')
  if [[ "$actual" != "$phase" ]]; then
    status=$(jq -c '{status}' <<< "$workflow")
    patch_upgrade_workflow_status "$name" "$status"
  fi
done
workflow_projection='[.items[] | [
  .metadata.labels["pipeline/runid"], .metadata.name, .metadata.namespace,
  .status.phase, .metadata.labels["pipeline/persistedFinalState"]
]] | sort_by(.[0])[] | @tsv'
jq -er "$workflow_projection" "$fixture/workflows.json" > "$evidence/captured-workflows.tsv"
"${kube[@]}" get workflows -o json | jq -er "$workflow_projection" > "$evidence/replayed-workflows.tsv"
diff -u "$evidence/captured-workflows.tsv" "$evidence/replayed-workflows.tsv"
# Recreated UIDs differ from the capture. All captured runs have a stored namespace.
mysql_db -N mlpipeline -e "SELECT UUID, JSON_UNQUOTE(JSON_EXTRACT(WorkflowRuntimeManifest, '$.metadata.name')), Namespace
  FROM run_details ORDER BY UUID" > "$evidence/saved-workflow-identities.tsv"
cut -f1-3 "$evidence/replayed-workflows.tsv" | diff -u "$evidence/saved-workflow-identities.tsv" -
"${kube[@]}" scale deployment metadata-grpc-deployment --replicas=1
"${kube[@]}" rollout status deployment/metadata-grpc-deployment --timeout=180s
"${kube[@]}" scale deployment ml-pipeline --replicas=1
"${kube[@]}" rollout status deployment/ml-pipeline --timeout=180s
port_forward "pod/$mysql_pod" 13306:3306
port_forward service/metadata-grpc-service 18080:8080
port_forward service/ml-pipeline 18888:8888
verify_api legacy-baseline --legacy
# A Service port-forward binds one Pod. Restart it after every API replacement.
stop_last_forward

export KFP_MLMD_MYSQL_DSN='root@tcp(127.0.0.1:13306)/mlpipeline?parseTime=true'
export KFP_MLMD_ADDRESS='127.0.0.1:18080'
if [[ -n "${KFP_MLMD_MYSQL_FOREGROUND_WRITE_BUDGET:-}" ]]; then
  # The test restores separate scratch schemas on this lane's disposable MySQL.
  KFP_MLMD_MYSQL_TEST_DSN='root@tcp(127.0.0.1:13306)/?parseTime=true' \
    go test ./backend/src/apiserver/migration/mlmd \
    -run '^TestMySQLCutoverForegroundWriteQualification$' -count=1 -v 2>&1 |
    tee "$evidence/foreground-write-qualification.log"
fi
if [[ "$test_ingress" == true ]]; then
  # Exercise the unsupported layout while the legacy API is still running.
  mysql_db mlpipeline -e 'ALTER TABLE jobs ROW_FORMAT=COMPRESSED'
  if "$binary" validate > "$evidence/blocked-compressed-caching-column.log" 2>&1; then
    echo 'Preflight accepted a compressed jobs table that needs EnableCaching.' >&2
    exit 1
  fi
  grep -q 'cannot add jobs.EnableCaching with MySQL ALGORITHM=INSTANT on ROW_FORMAT=COMPRESSED' \
    "$evidence/blocked-compressed-caching-column.log"
  mysql_db mlpipeline -e 'ALTER TABLE jobs ROW_FORMAT=DYNAMIC'
fi
"$binary" validate | tee "$evidence/validate-before-shutdown.json"
{
  echo "SET @writer_fence_preflight=1, @legacy_writer='kfp_legacy_cutover';"
  cat "$writer_fence"
} | mysql_import -N mlpipeline > "$evidence/writer-fence-preflight.txt"
if ! grep -qx '1' "$evidence/writer-fence-preflight.txt"; then
  echo 'Writer-fence preflight could not verify the legacy account or session visibility.' >&2
  exit 1
fi
if "$binary" --gate-only > "$evidence/old-api.log" 2>&1; then
  echo 'The writer fence accepted a running old API' >&2
  exit 1
fi
grep -q 'cutover record' "$evidence/old-api.log"
mysql_db -N -e "SELECT COUNT(*) FROM performance_schema.processlist WHERE USER='kfp_legacy_cutover'" |
  grep -Eq '^[1-9][0-9]*$'
# Exercise Workflow refusal with the corresponding SQL report still terminal.
run_id=$(jq -er '.[] | select(.case == "success-first") | .run_id' "$fixture/runs.json")
[[ "$run_id" =~ ^[[:xdigit:]-]{36}$ ]]
workflow=$(jq -er --arg run "$run_id" '.items[] | select(.metadata.labels["pipeline/runid"] == $run) | .metadata.name' "$fixture/workflows.json")
original_phase=$("${kube[@]}" get workflow "$workflow" -o jsonpath='{.status.phase}')
[[ "$original_phase" == 'Succeeded' ]]
[[ "$(mysql_db -N mlpipeline -e "SELECT COUNT(*) FROM run_details WHERE UUID='$run_id' AND UPPER(COALESCE(NULLIF(State, ''), Conditions))='SUCCEEDED' AND FinishedAtInSec>0")" == 1 ]]
patch_upgrade_workflow_status "$workflow" '{"status":{"phase":"Running"}}'
if "$binary" validate > "$evidence/blocked-workflow.json"; then
  echo "Preflight accepted active Workflow kubeflow/$workflow" >&2
  exit 1
fi
jq -e --arg blocker "Workflow kubeflow/$workflow is not terminal" \
  '.status == "blocked" and .blockers == [$blocker]' "$evidence/blocked-workflow.json"
patch_upgrade_workflow_status "$workflow" "$(jq -nc --arg phase "$original_phase" '{status:{phase:$phase}}')"
"$binary" validate | tee "$evidence/validate-after-workflow.json"

# Use a terminal source row without its final report to exercise read-only refusal.
finish_time=$(mysql_db -N mlpipeline -e "SELECT FinishedAtInSec FROM run_details WHERE UUID='$run_id'")
[[ "$finish_time" =~ ^[1-9][0-9]*$ ]]
mysql_db mlpipeline -e "UPDATE run_details SET FinishedAtInSec=NULL WHERE UUID='$run_id'"
if "$binary" validate > "$evidence/blocked.json"; then
  echo 'Preflight accepted a run without its final report' >&2
  exit 1
fi
jq -e --arg run "$run_id" '.status == "blocked" and any(.blockers[]; contains($run))' "$evidence/blocked.json"
mysql_db mlpipeline -e "UPDATE run_details SET FinishedAtInSec=$finish_time WHERE UUID='$run_id'"
"$binary" validate
available_disk_bytes=1073741824
mlmd_database_bytes=1048576
if [[ -n "$scale_executions" ]]; then
  {
    printf "SET @scale_executions=%s, @template_run='%s';\n" "$scale_executions" "$run_id"
    cat .github/resources/scripts/mlmd-upgrade-scale.sql
  } | mysql_import mlpipeline
  mysql_db -N -e "SELECT VERSION(), @@innodb_buffer_pool_size, @@log_bin, @@binlog_row_image" > "$evidence/mysql-settings.tsv"
  mysql_db -N -e "SELECT COUNT(*), MIN(OCTET_LENGTH(WorkflowRuntimeManifest)), MAX(OCTET_LENGTH(WorkflowRuntimeManifest)),
      SUM(OCTET_LENGTH(WorkflowRuntimeManifest)) FROM mlpipeline.run_details WHERE UUID LIKE '5ca1e000-%'" > "$evidence/synthetic-runs.tsv"
  mlmd_database_bytes=$(mysql_db -N -e "SET SESSION information_schema_stats_expiry=0;
    SELECT SUM(DATA_LENGTH+INDEX_LENGTH) FROM information_schema.TABLES WHERE TABLE_SCHEMA='metadb'")
  datadir=$(mysql_db -N -e 'SELECT @@datadir')
  available_disk_bytes=$("${mysql_exec[@]}" -- df -Pk "$datadir" | awk 'NR==2 {printf "%.0f\n", $4 * 1024}')
  [[ "$mlmd_database_bytes" =~ ^[1-9][0-9]*$ && "$available_disk_bytes" =~ ^[1-9][0-9]*$ ]]
  jq -n --argjson executions "$scale_executions" --argjson mlmd_bytes "$mlmd_database_bytes" \
    --argjson available_disk_bytes "$available_disk_bytes" \
    '{$executions, runs: ($executions / 10), artifacts: ($executions * 9 / 10), $mlmd_bytes, $available_disk_bytes}' > "$evidence/scale-input.json"
  "$binary" validate | tee "$evidence/scale-drained.json"
  table_ids > "$evidence/innodb-before.tsv"
  start_scale_observers
fi
mark_scale shutdown_requested
mark_scale drain_started
if [[ "$test_ingress" == true ]]; then
  # shellcheck source=.github/resources/scripts/mlmd-upgrade-ingress.sh
  source .github/resources/scripts/mlmd-upgrade-ingress.sh
  prepare_upgrade_ingress
  port_forward service/ml-pipeline 18878:8888
  # Keep the existing container-runtime check around the real cutover script.
  scale_down ml-pipeline verify_upgrade_drain "$run_id" "$workflow"
  stop_last_forward
  check_upgrade_ingress_offline legacy-offline
else
  scale_down ml-pipeline
fi
mysql_db -e "ALTER USER 'kfp_legacy_cutover'@'%' ACCOUNT LOCK"
old_api_uid=$("${kube[@]}" get deployment ml-pipeline -o jsonpath='{.metadata.uid}')
scheduler_uid=$("${kube[@]}" get deployment ml-pipeline-scheduledworkflow -o jsonpath='{.metadata.uid}')
[[ "$old_api_uid" =~ ^[[:xdigit:]-]{36}$ && "$scheduler_uid" =~ ^[[:xdigit:]-]{36}$ ]]
{
  printf "SET @namespace='kubeflow', @old_api='ml-pipeline', @old_api_uid='%s', @scheduler='ml-pipeline-scheduledworkflow', @scheduler_uid='%s', @legacy_writer='kfp_legacy_cutover';\n" \
    "$old_api_uid" "$scheduler_uid"
  cat "$writer_fence"
} | mysql_import mlpipeline
"$binary" --gate-only | tee "$evidence/fenced.json"
mark_scale drain_finished

mark_scale backup_started
mysql_dump --ignore-table=mlpipeline.mlmd_cutover_fence mlpipeline > "$root/kfp-backup.sql"
mark_scale backup_finished
manifest_checksums() {
  mysql_db -N mlpipeline -e 'SELECT UUID, SHA2(WorkflowRuntimeManifest,256) FROM run_details ORDER BY UUID'
}
manifest_checksums > "$root/manifests-before"
mlmd_checksum() {
  mysql_dump --skip-comments --order-by-primary metadb | sha256sum
}
mlmd_checksum > "$root/mlmd-before"
# Make one omitted Workflow report row look like a legacy cache row with an
# invalid execution ID. Both modes must report the skip without changing the
# expected native graph. The rollback backup above remains identical to 2.18.
invalid_row=$(mysql_db -N mlpipeline -e "SELECT UUID FROM tasks WHERE MLMDExecutionID='' ORDER BY UUID LIMIT 1")
[[ "$invalid_row" =~ ^[[:xdigit:]-]{36}$ ]]
mysql_db mlpipeline -e "UPDATE tasks SET MLMDExecutionID='invalid' WHERE UUID='$invalid_row'"
# Pin the fixture's migration clock so cache coverage survives as the capture ages.
mysql_import mlpipeline <<'SQL'
CREATE TABLE mlmd_migration_state (ID tinyint NOT NULL PRIMARY KEY, CacheCutoffInSec bigint NOT NULL) ENGINE=InnoDB;
INSERT INTO mlmd_migration_state SELECT 1, MAX(FinishedAtInSec) FROM run_details;
SQL

# Apply the target deployment and its migration RBAC without replacing the legacy DB,
# MLMD endpoint, or old runtime. Keep the target at zero until setup is complete.
"${kube[@]}" set env deployment/ml-pipeline DBCONFIG_USER- DBCONFIG_MYSQLCONFIG_USER-
"${kube[@]}" apply -f manifests/kustomize/base/pipeline/ml-pipeline-apiserver-role.yaml
kubectl kustomize --load-restrictor LoadRestrictionsNone .github/resources/manifests/standalone/default > "$root/target.yaml"
python3 .github/resources/scripts/mlmd_upgrade_deployment.py "$image" "$mode" < "$root/target.yaml" > "$root/native-api.yaml"
"${kube[@]}" apply -f "$root/native-api.yaml"
bash manifests/kustomize/components/mlmd-maintenance/render-migration-rbac.sh \
  kubeflow ml-pipeline ml-pipeline-scheduledworkflow > "$migration_rbac"
migration_rbac_needs_cleanup=true
kubectl apply -f "$migration_rbac"
if [[ -n "$scale_executions" && "$mode" == startup-only ]]; then
  "${kube[@]}" patch deployment ml-pipeline --type=merge \
    -p "{\"spec\":{\"progressDeadlineSeconds\":$rollout_timeout_seconds}}"
  "${kube[@]}" set env deployment/ml-pipeline MLMD_MIGRATION_AVAILABLE_DISK_BYTES="$available_disk_bytes" \
    MLMD_MIGRATION_DATABASE_BYTES="$mlmd_database_bytes"
fi
"${kube[@]}" set image deployment/ml-pipeline "ml-pipeline-api-server=$image"
"${kube[@]}" rollout status deployment/ml-pipeline --timeout=120s

verify_metadata_lock_visibility "$evidence/metadata-locks-before.tsv"
if [[ -z "$scale_executions" ]]; then
  table_ids > "$evidence/innodb-before.tsv"
  startup_schema_snapshot > "$evidence/schema-before.sql"
fi
start_startup_ddl_capture
if [[ "$scenario" == resume ]]; then
  read -r gap_uuid stop_uuid < <(python3 "$scale_script" interruption-ids "$scale_executions")
  [[ "$gap_uuid" =~ ^[[:xdigit:]-]{36}$ && "$stop_uuid" =~ ^[[:xdigit:]-]{36}$ ]]
  create_task_copy_failure_trigger "$stop_uuid"
fi
migration_args=(--multi-user=false --available-disk-bytes="$available_disk_bytes" --mlmd-database-bytes="$mlmd_database_bytes")
if [[ "$scenario" == resume ]]; then
  if [[ "$mode" == cli-first ]]; then
    if "$binary" "${migration_args[@]}" > "$evidence/interrupted.json" 2> "$evidence/interrupted.log"; then
      echo 'CLI migration completed despite the interruption trigger' >&2
      exit 1
    fi
  else
    "${kube[@]}" scale deployment ml-pipeline --replicas=1
    interruption_deadline=$((SECONDS + 2100))
    while (( SECONDS < interruption_deadline )); do
      for log_option in '' '--previous'; do
        log_args=()
        if [[ -n "$log_option" ]]; then log_args+=("$log_option"); fi
        if "${kube[@]}" --request-timeout=5s logs deployment/ml-pipeline "${log_args[@]}" > "$evidence/interrupted.log" 2>&1 &&
          grep -Fq 'scale resume interruption' "$evidence/interrupted.log"; then break 2; fi
      done
      sleep 5
    done
    grep -Fq 'scale resume interruption' "$evidence/interrupted.log"
    scale_down ml-pipeline
  fi
  grep -Fq 'scale resume interruption' "$evidence/interrupted.log"
  IFS=$'\t' read -r committed stop_present gap_present < <(mysql_db -N mlpipeline -e "
    SELECT COUNT(*), COUNT(CASE WHEN UUID='$stop_uuid' THEN 1 END),
      COUNT(CASE WHEN UUID='$gap_uuid' THEN 1 END) FROM tasks_migration_tmp")
  if [[ ! "$committed" =~ ^[1-9][0-9]*$ || "$stop_present" != 0 || "$gap_present" != 1 ]] ||
    (( committed >= scale_executions )); then
    echo 'Interruption did not leave the expected partially committed task copy' >&2
    exit 1
  fi
  [[ "$(mysql_db -N mlpipeline -e "DROP TRIGGER mlmd_resume_interrupt;
    DELETE FROM tasks_migration_tmp WHERE UUID='$gap_uuid'; SELECT ROW_COUNT()")" == 1 ]]
  jq -n --argjson committed_rows "$committed" --arg gap_uuid "$gap_uuid" --arg stop_uuid "$stop_uuid" \
    '{$committed_rows, $gap_uuid, $stop_uuid}' > "$evidence/resume-checkpoint.json"
fi
if [[ -n "$scale_executions" ]]; then
  sql_started=$(mysql_db -N -e 'SELECT NOW(6)')
  mark_scale migration_invoked
fi
if [[ "$mode" == cli-first ]]; then
  cli=("$binary")
  if [[ -n "$scale_executions" ]]; then
    cli=(/usr/bin/time -v -o "$evidence/cli-resources.txt" "$binary")
  else
    verify_cli_contention "$evidence/contended.log" "$binary" "${migration_args[@]}"
  fi
  if [[ "$test_ingress" == true ]]; then
    with_migration_offline_check "${cli[@]}" "${migration_args[@]}" \
      2> "$evidence/migration.log" | tee "$evidence/migration.json"
  else
    "${cli[@]}" "${migration_args[@]}" \
      2> "$evidence/migration.log" | tee "$evidence/migration.json"
  fi
  if [[ -n "$scale_executions" ]]; then
    mark_scale cli_finished
    sql_finished=$(mysql_db -N -e 'SELECT NOW(6)')
  fi
  jq -e --arg source "$invalid_row" --slurpfile fixture "$fixture/migration_fixture.json" \
    --argjson extra "${scale_executions:-0}" '
    $fixture[0].assertions.counts.target as $target |
    .status == "complete" and .tasks == ($target.tasks + $extra) and
    .artifacts == ($target.artifacts + $extra * 9 / 10) and .links == ($target.artifact_tasks + $extra * 9 / 10) and
    .skipped == [{kind: "legacy_cache_row", id: 0, source: $source, reason: "invalid MLMDExecutionID"}] and
    .skipped_by_kind == {legacy_cache_row: 1} and
    .skipped_by_reason == {legacy_cache_row: {"invalid MLMDExecutionID": 1}}
  ' "$evidence/migration.json"
fi

mark_scale target_start_requested
start_upgrade_api() {
  "${kube[@]}" scale deployment ml-pipeline --replicas=1
  "${kube[@]}" rollout status deployment/ml-pipeline --timeout="${rollout_timeout_seconds}s"
}
if [[ "$test_ingress" == true && "$mode" == startup-only ]]; then
  with_migration_offline_check start_upgrade_api
else
  start_upgrade_api
fi
if [[ -n "$scale_executions" && "$mode" == startup-only ]]; then
  sql_finished=$(mysql_db -N -e 'SELECT NOW(6)')
fi
port_forward service/ml-pipeline 18888:8888
"${kube[@]}" logs deployment/ml-pipeline > "$evidence/startup.log"
if [[ -n "$scale_executions" ]]; then
  resume_sql_counts "$sql_started" "$sql_finished" > "$evidence/migration-sql.json"
  jq -e '.engine_sessions > 0 and .staging_verification_selects_before_first_write > 0' \
    "$evidence/migration-sql.json"
  mysql_db -N -s -r mlpipeline -e 'SELECT Evidence FROM mlmd_migration_complete WHERE ID=1' |
    jq -Se '. | select(.version > 0 and (.tables | length == 3))' > "$evidence/completion-evidence.json"
  if [[ "$scenario" == resume ]]; then
    [[ "$(mysql_db -N mlpipeline -e "SELECT COUNT(*) FROM tasks WHERE UUID='$gap_uuid'")" == 1 ]]
  fi
  python3 "$scale_script" verify http://127.0.0.1:18888 "$scale_executions"
  counts=$(mysql_db -N mlpipeline -e 'SELECT (SELECT COUNT(*) FROM tasks),
    (SELECT COUNT(*) FROM artifacts), (SELECT COUNT(*) FROM artifact_tasks)')
  jq -e --arg counts "$counts" --argjson extra "$scale_executions" '
    .assertions.counts.target as $target |
    [$target.tasks + $extra, $target.artifacts + $extra * 9 / 10, $target.artifact_tasks + $extra * 9 / 10]
    | map(tostring) | join("\t") == $counts' "$fixture/migration_fixture.json"
  upgraded_pod=$("${kube[@]}" get pods -l "$(deployment_selector ml-pipeline)" -o json |
    jq -er '.items[] | select(.metadata.deletionTimestamp == null and .status.phase == "Running") | .metadata.name')
  [[ "$upgraded_pod" =~ ^[a-z0-9.-]+$ ]]
  for _ in {1..30}; do
    if [[ -f "$root/native" ]] && grep -Fq "$upgraded_pod/ml-pipeline-api-server" "$evidence/resources.jsonl"; then break; fi
    sleep 1
  done
  [[ -f "$root/native" ]]
  grep -Fq "$upgraded_pod/ml-pipeline-api-server" "$evidence/resources.jsonl"
  "${kube[@]}" get pod "$upgraded_pod" "$mysql_pod" -o json |
    jq '[.items[] | {pod: .metadata.name, containers: [.status.containerStatuses[] | {name, restartCount, lastState}]}]' \
      > "$evidence/container-restarts.json"
  if jq -e --arg pod "$upgraded_pod" '
      any(.[]; .pod == $pod and any(.containers[]; .restartCount > 0))' \
      "$evidence/container-restarts.json" >/dev/null; then
    "${kube[@]}" logs "$upgraded_pod" -c ml-pipeline-api-server --previous \
      > "$evidence/startup-previous.log" 2>&1 || true
  fi
  mark_scale verification_finished
  stop_scale_observers
  python3 "$scale_script" summarize "$evidence" > "$evidence/scale-summary.json"
  table_ids > "$evidence/innodb-after.tsv"
else
  verify_api native-upgrade
  table_ids > "$evidence/innodb-ready.tsv"
  startup_schema_snapshot > "$evidence/schema-ready.sql"
fi
verify_metadata_lock_visibility "$evidence/metadata-locks-after.tsv"
if [[ "$mode" == startup-only ]]; then
  grep -Fq "MLMD migration skipped legacy_cache_row 0 ($invalid_row): invalid MLMDExecutionID" "$evidence/startup.log"
  grep -Fq 'skipped=map[legacy_cache_row:1] skip_reasons=map[legacy_cache_row:map[invalid MLMDExecutionID:1]]' "$evidence/startup.log"
fi
manifest_checksums > "$root/manifests-after"
diff -u "$root/manifests-before" "$root/manifests-after"
stop_last_forward

if [[ -n "$scale_executions" ]]; then
  finish_startup_ddl_capture
  exit
fi

revoke_migration_rbac
scale_down metadata-grpc-deployment
mlmd_checksum > "$root/mlmd-after"
diff -u "$root/mlmd-before" "$root/mlmd-after"
"${kube[@]}" set env deployment/ml-pipeline METADATA_GRPC_SERVICE_HOST- METADATA_GRPC_SERVICE_PORT-
"${kube[@]}" rollout restart deployment/ml-pipeline
"${kube[@]}" rollout status deployment/ml-pipeline --timeout=180s
port_forward service/ml-pipeline 18888:8888
verify_api native-without-mlmd
table_ids > "$evidence/innodb-restarted.tsv"
startup_schema_snapshot > "$evidence/schema-restarted.sql"
finish_startup_ddl_capture
verify_fixture_startup_schema "$evidence"
receipt_snapshot > "$evidence/transfer-receipts-after.tsv"
diff -u "$evidence/transfer-receipts-before.tsv" "$evidence/transfer-receipts-after.tsv"
if grep -iwq transfer_receipts "$evidence/startup-ddl.tsv"; then
  echo 'Upgrade issued unexpected DDL for transfer_receipts' >&2
  exit 1
fi

# Keep the released database and storage in place. Only start the target
# workload controllers after validating the migrated snapshot without MLMD.
python3 .github/resources/scripts/mlmd_upgrade_deployment.py "$image" "$mode" --runtime < "$root/target.yaml" > "$root/native-runtime.yaml"
"${kube[@]}" apply -f "$root/native-runtime.yaml"
for deployment in workflow-controller ml-pipeline-persistenceagent ml-pipeline-scheduledworkflow; do
  "${kube[@]}" rollout status "deployment/$deployment" --timeout=180s
done
python3 .github/resources/scripts/verify_mlmd_upgrade.py runtime http://127.0.0.1:18888 \
  test_data/sdk_compiled_pipelines/valid/critical/producer_consumer_param_pipeline.yaml |
  tee "$evidence/native-runtime.json"

# Wait for persistence-agent reports in addition to the native task API reads.
workflow_names=()
for workload in one_off recurring; do
  smoke_run=$(jq -er --arg workload "$workload" '.[$workload].run.run_id' "$evidence/native-runtime.json")
  [[ "$smoke_run" =~ ^[[:xdigit:]-]{36}$ ]]
  deadline=$((SECONDS + 90))
  while true; do
    "${kube[@]}" --request-timeout=10s get workflows -l "pipeline/runid=$smoke_run" -o json > "$root/$workload-workflows.json"
    if jq -e '.items | length == 1 and .[0].status.phase == "Succeeded"
      and .[0].metadata.labels["pipeline/persistedFinalState"] == "true"' "$root/$workload-workflows.json" > /dev/null; then
      break
    fi
    if (( SECONDS >= deadline )); then
      echo "Workflow for run $smoke_run never reported its final state" >&2
      exit 1
    fi
    sleep 2
  done
  jq '.items[0] | {name: .metadata.name, uid: .metadata.uid, labels: .metadata.labels, phase: .status.phase}' \
    "$root/$workload-workflows.json" > "$evidence/$workload-workflow.json"
  workflow_names+=("$(jq -er .name "$evidence/$workload-workflow.json")")
done

# Quiesce the disposable workloads before restoring the pre-cutover database.
scale_down ml-pipeline-scheduledworkflow
recurring_id=$(jq -er .recurring_run_id "$evidence/native-runtime.json")
[[ "$recurring_id" =~ ^[[:xdigit:]-]{36}$ ]]
curl --fail --silent --show-error --max-time 20 -X DELETE "http://127.0.0.1:18888/apis/v2/recurringruns/$recurring_id"
"${kube[@]}" delete workflows "${workflow_names[@]}" --ignore-not-found --timeout=90s
for name in "${workflow_names[@]}"; do
  selector="workflows.argoproj.io/workflow=$name"
  if [[ -n "$("${kube[@]}" get pods -l "$selector" -o name)" ]]; then
    "${kube[@]}" wait --for=delete pods -l "$selector" --timeout=90s
  fi
done
scale_down workflow-controller
scale_down ml-pipeline-persistenceagent
mlmd_checksum > "$root/mlmd-after-runtime"
diff -u "$root/mlmd-before" "$root/mlmd-after-runtime"
stop_last_forward

if [[ "$test_ingress" == true ]]; then
  check_upgrade_ingress_offline candidate-ready-gated
  reopen_upgrade_ingress native-reopened
fi

# Roll back only the KFP database and API. The paired MLMD schema was never replaced.
scale_down ml-pipeline
if [[ "$test_ingress" == true ]]; then
  gate_offline_upgrade_ingress
  check_upgrade_ingress_offline rollback-offline
fi
mysql_db -e 'DROP DATABASE mlpipeline; CREATE DATABASE mlpipeline'
mysql_import mlpipeline < "$root/kfp-backup.sql"
mysql_db -e "ALTER USER 'kfp_legacy_cutover'@'%' ACCOUNT UNLOCK"
"${kube[@]}" scale deployment metadata-grpc-deployment --replicas=1
"${kube[@]}" rollout status deployment/metadata-grpc-deployment --timeout=180s
"${kube[@]}" apply -f "$root/legacy-api.json"
"${kube[@]}" rollout status deployment/ml-pipeline --timeout=180s
port_forward service/ml-pipeline 18888:8888
verify_api legacy-rollback --legacy
if [[ "$test_ingress" == true ]]; then
  reopen_upgrade_ingress legacy-reopened
fi
