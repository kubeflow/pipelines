-- Copyright 2026 The Kubeflow Authors
-- SPDX-License-Identifier: Apache-2.0

-- Run as the view definer in the KFP schema. Before shutdown, set
-- @writer_fence_preflight=1 and @legacy_writer. Proceed only if the result is 1.
-- After shutdown, set @writer_fence_preflight=0 and also set @namespace,
-- @old_api, @old_api_uid, @scheduler and @scheduler_uid to publish the view.
SET @mariadb = LOCATE('MariaDB', VERSION()) > 0;
SET @accounts = IF(@mariadb, 'mysql.global_priv', 'mysql.user');
SET @sessions = IF(@mariadb, 'information_schema.PROCESSLIST', 'performance_schema.processlist');
SET @unlocked = IF(@mariadb,
  'NOT COALESCE(JSON_TYPE(JSON_EXTRACT(Priv, ''$.account_locked'')) = ''BOOLEAN'' AND JSON_UNQUOTE(JSON_EXTRACT(Priv, ''$.account_locked'')) = ''true'', FALSE)',
  'account_locked <> ''Y''');

SET @legacy_writer_literal = CONCAT('CONVERT(0x', HEX(@legacy_writer), ' USING utf8mb4)');
-- MariaDB can hide other users' sessions without a query error. Require a
-- direct PROCESS grant for its definer. MySQL also accepts role-based grants.
SET @fence_visibility = CONCAT(
  IF(@mariadb, CONCAT(
    '(SELECT COUNT(*) = 1 AND COALESCE(MAX(Process_priv = ''Y''), FALSE) FROM mysql.user ',
    'WHERE BINARY CONCAT(User, ''@'', Host) = BINARY CURRENT_USER()) AND '), ''),
  'EXISTS (SELECT 1 FROM ', @sessions, ' WHERE ID = CONNECTION_ID()) ',
  'AND EXISTS (SELECT 1 FROM ', @accounts, ' WHERE BINARY User = ', @legacy_writer_literal, ')');
SET @unlocked_writer = CONCAT('EXISTS (SELECT 1 FROM ', @accounts,
  ' WHERE BINARY User = ', @legacy_writer_literal, ' AND ', @unlocked, ')');
SET @live_writer = CONCAT('EXISTS (SELECT 1 FROM ', @sessions, ' WHERE BINARY USER = ', @legacy_writer_literal, ')');

-- Preflight resolves the same columns and privileges while the legacy writer is still active.
SET @fence_sql = IF(COALESCE(@writer_fence_preflight, 0) = 1,
  CONCAT('SELECT (', @fence_visibility, ' AND (', @unlocked_writer, ') IN (0, 1) AND (',
    @live_writer, ') IN (0, 1)) AS WriterFencePreflightReady'),
  CONCAT(
    'CREATE OR REPLACE SQL SECURITY DEFINER VIEW mlmd_cutover_fence AS SELECT ',
    'CONVERT(0x', HEX(@namespace), ' USING utf8mb4) AS Namespace, ',
    'CONVERT(0x', HEX(@old_api), ' USING utf8mb4) AS OldAPI, ',
    'CONVERT(0x', HEX(@old_api_uid), ' USING utf8mb4) AS OldAPIUID, ',
    'CONVERT(0x', HEX(@scheduler), ' USING utf8mb4) AS Scheduler, ',
    'CONVERT(0x', HEX(@scheduler_uid), ' USING utf8mb4) AS SchedulerUID, ',
    @fence_visibility, ' AND NOT ', @unlocked_writer, ' AND NOT ', @live_writer, ' AS WritersFenced'));
PREPARE mlmd_writer_fence FROM @fence_sql;
EXECUTE mlmd_writer_fence;
DEALLOCATE PREPARE mlmd_writer_fence;
