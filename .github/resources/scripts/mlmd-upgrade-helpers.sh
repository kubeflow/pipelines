#!/usr/bin/env bash
# Copyright 2026 The Kubeflow Authors
# SPDX-License-Identifier: Apache-2.0

# The pinned standalone fixture uses the mysql container and an empty root
# password. Keep the in-pod client on TCP even if the container uses a socket.
mysql_connection=(--protocol=TCP --host=127.0.0.1 --port=3306 --user=root)

wait_for_upgrade_mysql() {
  local namespace="$1" selector result deadline
  local mysql_kube=(kubectl -n "$namespace")
  timeout -k 5s 130s "${mysql_kube[@]}" rollout status deployment/mysql --timeout=120s
  selector=$(deployment_selector mysql)
  mysql_pod=$(timeout -k 5s 20s "${mysql_kube[@]}" get pods -l "$selector" -o json |
    jq -er '[.items[] | select(.metadata.deletionTimestamp == null and .status.phase == "Running"
      and any(.status.conditions[]?; .type == "Ready" and .status == "True")
      and any(.spec.containers[]; .name == "mysql"))] |
      if length == 1 then .[0].metadata.name else error("expected one ready MySQL pod") end')
  mysql_exec=("${mysql_kube[@]}" exec "$mysql_pod" -c mysql)
  deadline=$((SECONDS + 60))
  while (( SECONDS < deadline )); do
    if result=$(timeout -k 2s 8s "${mysql_exec[@]}" -- mysql --no-defaults "${mysql_connection[@]}" \
      --connect-timeout=3 -N -e 'SELECT 1' 2>&1) && [[ "$result" == 1 ]]; then
      printf 'MySQL TCP query ready on pod/%s (container mysql)\n' "$mysql_pod"
      return
    fi
    printf 'Waiting for MySQL in pod/%s: %s\n' "$mysql_pod" "$result" >&2
    sleep 2
  done
  echo 'MySQL did not accept the TCP readiness query before fixture replay' >&2
  return 1
}

mysql_db() {
  timeout -k 5s 90s "${mysql_exec[@]}" -- mysql --no-defaults "${mysql_connection[@]}" --connect-timeout=5 "$@"
}

mysql_import() {
  timeout -k 5s 120s "${mysql_exec[@]}" -i -- mysql --no-defaults "${mysql_connection[@]}" --connect-timeout=5 "$@"
}

mysql_dump() {
  timeout -k 5s 120s "${mysql_exec[@]}" -- mysqldump --no-defaults "${mysql_connection[@]}" \
    --single-transaction --set-gtid-purged=OFF "$@"
}

# Qualify lock visibility on the disposable CI server before and after cutover.
verify_metadata_lock_visibility() {
  local evidence="$1"
  mysql_db -N -e "
    SELECT @@GLOBAL.performance_schema, @@GLOBAL.performance_schema_max_metadata_locks,
      EXISTS (SELECT 1 FROM performance_schema.setup_instruments
              WHERE NAME='wait/lock/metadata/sql/mdl' AND ENABLED='YES');
    SHOW GLOBAL STATUS WHERE Variable_name = 'Performance_schema_metadata_lock_lost';" > "$evidence"
  if ! awk -F '\t' '
    NR == 1 && NF == 3 && $1 == 1 && ($2 == -1 || $2 > 0) && $3 == 1 { enabled = 1 }
    NR == 2 && NF == 2 && tolower($1) == "performance_schema_metadata_lock_lost" && $2 == "0" { complete = 1 }
    END { exit !(NR == 2 && enabled && complete) }
  ' "$evidence"; then
    echo 'CI MySQL metadata-lock instrumentation is disabled, unavailable, or has lost records' >&2
    cat "$evidence" >&2
    return 1
  fi
}

startup_schema_snapshot() {
  mysql_dump --no-data --skip-comments --skip-triggers --skip-add-drop-table mlpipeline |
    sed -E '/^\) ENGINE=/s/ AUTO_INCREMENT=[0-9]+//'
}

# Keep released table definitions except for intentional cutover changes.
stable_fixture_schema() {
  local snapshot="$1" cutover_tables="$2"
  awk -v cutover_tables="$cutover_tables" '
    /^CREATE TABLE `/ { split($0, fields, "`"); table = fields[2] }
    table && table !~ ("^" cutover_tables "$") {
      if (table !~ /^(jobs|run_details)$/ || $0 !~ /^  `EnableCaching` tinyint\(1\) DEFAULT NULL,?$/) print
    }
    /^\) ENGINE=/ { table = "" }
  ' "$snapshot"
}

verify_fixture_startup_schema() {
  local evidence="$1" table before_id ready_id added_pattern cutover_tables
  # runtime_runs and runtime_tasks belong to the KFP runtime (KEP-15214). They
  # are created empty with the other models and stay empty on a cluster.
  local added_tables=(artifacts artifact_tasks artifact_write_identities mlmd_migration_complete recurring_run_report_states
    runtime_runs runtime_tasks)
  added_pattern=$(IFS='|'; printf '%s' "${added_tables[*]}")
  cutover_tables="(tasks|transfer_identities|$added_pattern)"
  # Migration replaces tasks and transfer_identities. Other released tables
  # keep their IDs, including those that receive EnableCaching instantly.
  for table in tasks transfer_identities; do
    before_id=$(awk -v name="mlpipeline/$table" '$1 == name {print $2}' "$evidence/innodb-before.tsv")
    ready_id=$(awk -v name="mlpipeline/$table" '$1 == name {print $2}' "$evidence/innodb-ready.tsv")
    if [[ -z "$before_id" || -z "$ready_id" || "$before_id" == "$ready_id" ]]; then
      echo "Expected $table to be replaced by the cutover" >&2
      return 1
    fi
  done
  awk -F '\t' 'BEGIN {OFS = "\t"; print "Table", "BeforeID", "ReadyID"}
    NR == FNR {before[$1] = $2; next}
    $1 ~ /^mlpipeline\/(jobs|run_details)$/ {print $1, before[$1], $2}
  ' "$evidence/innodb-before.tsv" "$evidence/innodb-ready.tsv" > "$evidence/enable-caching-table-ids.tsv"
  cat "$evidence/enable-caching-table-ids.tsv"
  diff -u \
    <(awk '$1 !~ /^mlpipeline\/(tasks|transfer_identities)$/' "$evidence/innodb-before.tsv") \
    <(awk -v cutover_tables="$cutover_tables" '$1 !~ ("^mlpipeline/" cutover_tables "$")' "$evidence/innodb-ready.tsv") || return
  for table in "${added_tables[@]}"; do
    awk -v name="mlpipeline/$table" '$1 == name {found = 1} END {exit !found}' "$evidence/innodb-ready.tsv" || {
      echo "Missing expected native table $table" >&2
      return 1
    }
  done
  diff -u \
    <(stable_fixture_schema "$evidence/schema-before.sql" "$cutover_tables") \
    <(stable_fixture_schema "$evidence/schema-ready.sql" "$cutover_tables") || return
  diff -u "$evidence/innodb-ready.tsv" "$evidence/innodb-restarted.tsv" || return
  diff -u "$evidence/schema-ready.sql" "$evidence/schema-restarted.sql"
}

task_staging_ddl() {
  awk '{gsub(/`tasks`/, "`tasks_migration_tmp`"); print} /;$/ {exit}' \
    backend/src/apiserver/migration/mlmd/schema.sql
}

# Arm a failure inside a later copy transaction using the engine's staging DDL.
create_task_copy_failure_trigger() {
  local stop_uuid="$1"
  {
    task_staging_ddl
    cat <<SQL
DELIMITER //
CREATE TRIGGER mlmd_resume_interrupt BEFORE INSERT ON tasks_migration_tmp
FOR EACH ROW
BEGIN
  IF NEW.UUID = '$stop_uuid' THEN
    SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'scale resume interruption';
  END IF;
END//
DELIMITER ;
SQL
  } | mysql_import mlpipeline
}

# Startup can reuse the engine's connection. Count only lock intervals that
# contain staging verification, from the acquisition command through release.
resume_sql_counts() {
  local started="$1" finished="$2"
  mysql_db -N -e "
    WITH commands AS (
      SELECT event_time, thread_id, command_type, CONVERT(argument USING utf8mb4) AS sql_text
      FROM mysql.general_log
      WHERE event_time >= '$started' AND event_time < '$finished'
        AND command_type IN ('Query', 'Prepare', 'Execute')
    ), lock_windows AS (
      SELECT acquired.thread_id, acquired.event_time AS acquired_at,
        (SELECT MIN(released.event_time) FROM commands released
         WHERE released.thread_id = acquired.thread_id
           AND released.event_time > acquired.event_time
           AND released.command_type IN ('Query', 'Execute')
           AND released.sql_text LIKE 'SELECT RELEASE_LOCK(''kfp:mlmd-migration:%') AS released_at
      FROM commands acquired
      WHERE acquired.command_type IN ('Query', 'Execute')
        AND acquired.sql_text LIKE 'SELECT GET_LOCK(''kfp:mlmd-migration:%'
    ), engine_commands AS (
      SELECT cmd.* FROM commands cmd JOIN lock_windows lock_span
        ON cmd.thread_id = lock_span.thread_id
        AND cmd.event_time BETWEEN lock_span.acquired_at AND lock_span.released_at
      WHERE EXISTS (
        SELECT 1 FROM commands probe WHERE probe.thread_id = lock_span.thread_id
          AND probe.event_time BETWEEN lock_span.acquired_at AND lock_span.released_at
          AND probe.command_type IN ('Query', 'Execute')
          AND probe.sql_text LIKE 'SELECT UUID, CONCAT_WS(%FROM \`tasks_migration_tmp\` WHERE UUID=%'
      )
    ), staging_checks AS (
      SELECT event_time FROM engine_commands
      WHERE command_type IN ('Query', 'Execute')
        AND sql_text LIKE 'SELECT UUID, CONCAT_WS(%FROM \`tasks_migration_tmp\` WHERE UUID=%'
    ), first_write AS (
      SELECT MIN(event_time) AS time FROM engine_commands
      WHERE command_type IN ('Query', 'Execute')
        AND sql_text LIKE 'INSERT IGNORE INTO \`tasks_migration_tmp\` (%'
    )
    SELECT JSON_OBJECT(
      'engine_sessions', COUNT(DISTINCT thread_id),
      'query_commands', COUNT(CASE WHEN command_type = 'Query' THEN 1 END),
      'prepare_commands', COUNT(CASE WHEN command_type = 'Prepare' THEN 1 END),
      'execute_commands', COUNT(CASE WHEN command_type = 'Execute' THEN 1 END),
      'response_bearing_sql_commands', COUNT(*),
      'staging_verification_selects', (SELECT COUNT(*) FROM staging_checks),
      'staging_verification_selects_before_first_write',
        (SELECT COUNT(*) FROM staging_checks, first_write WHERE event_time < first_write.time)
    ) FROM engine_commands"
}

verify_cli_contention() (
  local lock_log="$1"
  shift
  local lock_sql="CONCAT('kfp:mlmd-migration:', LEFT(SHA2(IF(@@lower_case_table_names=0, DATABASE(), LOWER(DATABASE())), 256), 40))"
  local lock_pid commands responses owner acquired released
  coproc MYSQL_LOCK {
    exec timeout -k 5s 125s "${mysql_exec[@]}" -i -- mysql --no-defaults "${mysql_connection[@]}" \
      --connect-timeout=5 --batch --skip-column-names --unbuffered mlpipeline
  }
  lock_pid=$MYSQL_LOCK_PID
  trap 'kill "$lock_pid" 2>/dev/null || true; wait "$lock_pid" 2>/dev/null || true' EXIT
  exec {commands}>&"${MYSQL_LOCK[1]}" {responses}<&"${MYSQL_LOCK[0]}"
  printf 'SET SESSION wait_timeout=120; SELECT CONNECTION_ID(), GET_LOCK(%s, 0);\n' "$lock_sql" >&"$commands"
  IFS=$'\t' read -r -t 10 owner acquired <&"$responses"
  [[ "$owner" =~ ^[0-9]+$ && "$acquired" == 1 ]]
  [[ "$(mysql_db -N mlpipeline -e "SELECT IS_USED_LOCK($lock_sql)")" == "$owner" ]]
  if timeout -k 5s 90s "$@" > "$lock_log" 2>&1; then
    echo 'The CLI migrated while another connection owned the lock' >&2
    exit 1
  fi
  grep -q 'MLMD migration already in progress' "$lock_log"
  [[ "$(mysql_db -N mlpipeline -e "SELECT IS_USED_LOCK($lock_sql)")" == "$owner" ]]
  printf 'SELECT RELEASE_LOCK(%s);\nquit\n' "$lock_sql" >&"$commands"
  read -r -t 10 released <&"$responses"
  [[ "$released" == 1 ]]
  [[ "$(mysql_db -N mlpipeline -e "SELECT IS_USED_LOCK($lock_sql)")" == NULL ]]
  wait "$lock_pid"
  trap - EXIT
)

patch_upgrade_workflow_status() {
  # The pinned Argo Workflow CRD exposes status on the main resource.
  # shellcheck disable=SC2154 # The runner supplies the namespaced kubectl command.
  "${kube[@]}" patch workflow "$1" --type=merge -p "$2"
}
