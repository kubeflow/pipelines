-- Copyright 2026 The Kubeflow Authors
-- SPDX-License-Identifier: Apache-2.0
-- Synthetic history for a fresh disposable database only. Native and imported
-- runs deliberately share the same workflow and executor Pod names.
START TRANSACTION;
CREATE TEMPORARY TABLE log_cases (run_id VARCHAR(64), ns VARCHAR(63), origin VARCHAR(64));
INSERT INTO log_cases VALUES
  ('run-a', 'logs-a', ''), ('imported-a', 'logs-a', 'original'),
  ('run-b', 'logs-b', ''), ('imported-b', 'logs-b', 'original');

SET @spec = '{
  "pipelineInfo":{"name":"log-load"},
  "root":{"dag":{"tasks":{
    "print":{"taskInfo":{"name":"print"},"componentRef":{"name":"print"}},
    "initialize":{"taskInfo":{"name":"initialize"},"componentRef":{"name":"print"}}
  }}},
  "components":{"print":{"executorLabel":"exec-print"}},
  "deploymentSpec":{"executors":{"exec-print":{"container":{"image":"unused-test-image"}}}}
}';
INSERT INTO run_details (
  UUID, DisplayName, Name, Description, Namespace, ExperimentUUID, ImportedFrom, StorageState,
  ServiceAccount, PipelineId, PipelineName, CreatedAtInSec, Conditions, State,
  PipelineRuntimeManifest, WorkflowRuntimeManifest, PipelineSpecManifest,
  WorkflowSpecManifest, RuntimeParameters, Parameters, PipelineRoot, PipelineVersionId,
  JobUUID, StateHistory, PipelineContextId, PipelineRunContextId
)
SELECT run_id, run_id, 'shared-wf', '', ns, CONCAT('exp-', ns), origin, 'AVAILABLE',
  'default', '', '', 1, 'Succeeded', 'SUCCEEDED', '{}',
  JSON_OBJECT(
    'apiVersion', 'argoproj.io/v1alpha1', 'kind', 'Workflow',
    'metadata', JSON_OBJECT('name', 'shared-wf', 'namespace', ns,
      'creationTimestamp', IF(origin = '', '2026-12-11T12:00:00Z', '2026-12-10T12:00:00Z'))
  ), @spec, '', '{}', '[]', '', '', '', '[]', 0, 0
FROM log_cases;

INSERT INTO tasks (UUID, Namespace, RunUUID, pods, CreatedAtInSec, Fingerprint, Name,
                   DisplayName, State, Type, TypeAttrs, ScopePath)
SELECT CONCAT(run_id, '-root'), ns, run_id, '[]', 1, run_id, 'root', 'root', 2, 1, '{}', 'root'
FROM log_cases;

INSERT INTO tasks (UUID, Namespace, RunUUID, pods, CreatedAtInSec, Fingerprint, Name,
                   DisplayName, State, Type, TypeAttrs, ScopePath, ParentTaskUUID)
SELECT CONCAT(run_id, '-print'), ns, run_id, '[{"name":"live-pod","type":2}]', 1,
  run_id, 'print', 'print', 2, 2, '{}', 'root.print', CONCAT(run_id, '-root')
FROM log_cases;

INSERT INTO tasks (UUID, Namespace, RunUUID, pods, CreatedAtInSec, Fingerprint, Name,
                   DisplayName, State, Type, TypeAttrs, ScopePath, ParentTaskUUID)
SELECT CONCAT(run_id, '-initialize'), ns, run_id, '[{"name":"init-driver","type":1}]', 1,
  run_id, 'initialize', 'initialize', 2, 2, '{}', 'root.initialize', CONCAT(run_id, '-root')
FROM log_cases;

COMMIT;
