-- Copyright 2026 The Kubeflow Authors
-- SPDX-License-Identifier: Apache-2.0

-- The disposable runner supplies @scale_executions and @template_run.
-- Ten executions per terminal run: one root and nine independent producers.
CREATE TEMPORARY TABLE scale_tasks (id INT PRIMARY KEY, root_id INT NOT NULL, run_id CHAR(36) NOT NULL)
WITH RECURSIVE digit AS (SELECT 0 AS n UNION ALL SELECT n + 1 FROM digit WHERE n < 9),
numbers AS (
  SELECT a.n + 10*b.n + 100*c.n + 1000*d.n + 10000*e.n AS n
  FROM digit a CROSS JOIN digit b CROSS JOIN digit c CROSS JOIN digit d CROSS JOIN digit e
)
SELECT 1000000 + n AS id, 1000000 + n - MOD(n, 10) AS root_id,
       CONCAT('5ca1e000-0000-4000-8000-', LPAD(n DIV 10, 12, '0')) AS run_id
FROM numbers WHERE n < @scale_executions;

START TRANSACTION;
INSERT INTO mlpipeline.run_details
  (UUID, DisplayName, Name, Description, Namespace, ExperimentUUID, StorageState,
   ServiceAccount, PipelineId, PipelineVersionId, PipelineName, PipelineSpecManifest,
   RuntimeParameters, CreatedAtInSec, FinishedAtInSec, Conditions, State,
   PipelineRuntimeManifest, WorkflowRuntimeManifest, PipelineRunContextId)
SELECT s.run_id, CONCAT('scale-', s.root_id), CONCAT('scale-', s.root_id), '',
       r.Namespace, r.ExperimentUUID, r.StorageState, r.ServiceAccount, r.PipelineId,
       r.PipelineVersionId, r.PipelineName, r.PipelineSpecManifest, r.RuntimeParameters,
       r.CreatedAtInSec, r.FinishedAtInSec, r.Conditions, r.State, '',
       JSON_SET(r.WorkflowRuntimeManifest, '$.metadata.name', CONCAT('scale-', s.root_id),
                '$.metadata.labels."pipeline/runid"', s.run_id), s.root_id
FROM scale_tasks s JOIN mlpipeline.run_details r ON r.UUID = @template_run
WHERE s.id = s.root_id;

INSERT INTO metadb.Context (id, type_id, name)
SELECT id, (SELECT id FROM metadb.Type WHERE name = 'system.PipelineRun'), run_id
FROM scale_tasks WHERE id = root_id;

INSERT INTO metadb.Execution (id, type_id, last_known_state, name)
SELECT s.id, t.id, 3, IF(s.id = s.root_id, CONCAT('run/', s.run_id), CONCAT('task/', s.root_id, '/produce-', s.id, '/-1'))
FROM scale_tasks s JOIN metadb.Type t
ON t.name = IF(s.id = s.root_id, 'system.DAGExecution', 'system.ContainerExecution');

INSERT INTO metadb.Association (context_id, execution_id)
SELECT root_id, id FROM scale_tasks;

INSERT INTO metadb.ExecutionProperty (execution_id, name, is_custom_property, int_value, string_value)
SELECT id, 'parent_dag_id', 1, root_id, NULL FROM scale_tasks WHERE id <> root_id;

INSERT INTO metadb.ExecutionProperty (execution_id, name, is_custom_property, string_value)
SELECT id, 'task_name', 1, CONCAT('produce-', id) FROM scale_tasks WHERE id <> root_id;

INSERT INTO metadb.ExecutionProperty (execution_id, name, is_custom_property, string_value)
SELECT id, 'display_name', 1, CONCAT('scale-', id) FROM scale_tasks;

INSERT INTO metadb.Artifact (id, type_id, uri, state, name)
SELECT id, (SELECT id FROM metadb.Type WHERE name = 'system.Dataset'),
       CONCAT('minio://mlpipeline/scale/', id), 2, CONCAT('dataset-', id)
FROM scale_tasks WHERE id <> root_id;

INSERT INTO metadb.Attribution (context_id, artifact_id)
SELECT root_id, id FROM scale_tasks WHERE id <> root_id;

INSERT INTO metadb.Event (id, artifact_id, execution_id, type)
SELECT id, id, id, 4 FROM scale_tasks WHERE id <> root_id;

INSERT INTO metadb.EventPath (event_id, is_index_step, step_key)
SELECT id, 0, 'dataset' FROM scale_tasks WHERE id <> root_id;
COMMIT;
