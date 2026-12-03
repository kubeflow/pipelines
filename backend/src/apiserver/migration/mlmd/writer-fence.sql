-- Copyright 2026 The Kubeflow Authors
-- SPDX-License-Identifier: Apache-2.0

-- Run as the database administrator in the KFP schema only after verifying
-- shutdown of the released API and recurring controller. Each cutover has
-- one dedicated legacy writer username (all MySQL host entries are checked).
-- Set @namespace, @old_api, @old_api_uid, @scheduler, @scheduler_uid,
-- and @legacy_writer before sourcing this file.
SET @legacy_writer_literal = CONCAT('CONVERT(0x', HEX(@legacy_writer), ' USING utf8mb4)');
SET @fence_ddl = CONCAT(
  'CREATE OR REPLACE SQL SECURITY DEFINER VIEW mlmd_cutover_fence AS SELECT ',
  'CONVERT(0x', HEX(@namespace), ' USING utf8mb4) AS Namespace, ',
  'CONVERT(0x', HEX(@old_api), ' USING utf8mb4) AS OldAPI, ',
  'CONVERT(0x', HEX(@old_api_uid), ' USING utf8mb4) AS OldAPIUID, ',
  'CONVERT(0x', HEX(@scheduler), ' USING utf8mb4) AS Scheduler, ',
  'CONVERT(0x', HEX(@scheduler_uid), ' USING utf8mb4) AS SchedulerUID, ',
  'EXISTS (SELECT 1 FROM mysql.user WHERE BINARY User = ', @legacy_writer_literal, ') ',
  'AND NOT EXISTS (SELECT 1 FROM mysql.user WHERE BINARY User = ', @legacy_writer_literal, ' AND account_locked <> ''Y'') ',
  'AND EXISTS (SELECT 1 FROM performance_schema.processlist WHERE ID = CONNECTION_ID()) ',
  'AND NOT EXISTS (SELECT 1 FROM performance_schema.processlist WHERE BINARY USER = ', @legacy_writer_literal, ') AS WritersFenced'
);
PREPARE mlmd_publish_fence FROM @fence_ddl;
EXECUTE mlmd_publish_fence;
DEALLOCATE PREPARE mlmd_publish_fence;
