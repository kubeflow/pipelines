// Copyright 2018 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

import * as express from 'express';
import { Response } from 'express-serve-static-core';
import * as fs from 'fs';
import * as _path from 'path';
import { ArtifactArtifactType, V2Artifact, V2ArtifactTask, V2IOType } from '../src/apisv2/artifact';
import {
  V2Experiment,
  V2ExperimentStorageState,
  V2ListExperimentsResponse,
} from '../src/apisv2/experiment';
import { V2Filter, V2PredicateOperation } from '../src/apisv2/filter';
import {
  V2ListPipelineVersionsResponse,
  V2ListPipelinesResponse,
  V2Pipeline,
  V2PipelineVersion,
} from '../src/apisv2/pipeline';
import {
  V2ListRecurringRunsResponse,
  V2RecurringRun,
  V2RecurringRunStatus,
  V2Trigger,
} from '../src/apisv2/recurringrun';
import {
  PipelineTaskTaskPodType,
  PipelineTaskTaskState,
  PipelineTaskTaskType,
  V2ListRunsResponse,
  V2PipelineTask,
  V2Run,
  V2RunStorageState,
  V2RuntimeState,
} from '../src/apisv2/run';
import {
  ExperimentSortKeys,
  JobSortKeys,
  PipelineSortKeys,
  PipelineVersionSortKeys,
  RunSortKeys,
} from '../src/lib/Apis';
import { data as fixedData } from './fixed-data';
import {
  sampleDriverLogs,
  sampleRunTasks,
  sampleTaskLogs,
  sampleRetryTaskLogs,
} from './sample-run-tasks';
import registerTensorboardProxy from './tensorboard-proxy';
import datasetPreview from './data/v2/artifact-previews/dataset.json';
import modelPreview from './data/v2/artifact-previews/model.json';

const rocMetadataJsonPath = './eval-output/metadata.json';
const rocMetadataJsonPath2 = './eval-output/metadata2.json';
const rocDataPath = './eval-output/roc.csv';
const rocDataPath2 = './eval-output/roc2.csv';
const tableDataPath = './eval-output/table.csv';

const confusionMatrixMetadataJsonPath = './model-output/metadata.json';
const confusionMatrixPath = './model-output/confusion_matrix.csv';
const helloWorldHtmlPath = './model-output/hello-world.html';
const helloWorldBigHtmlPath = './model-output/hello-world-big.html';

const v2Prefix = '/apis/v2';
const mockNativeRunId = 'e0115ac1-0479-4194-a22d-01e65e09a32b';

const mockV2Artifacts: V2Artifact[] = [
  {
    artifact_id: 'mock-artifact-1',
    created_at: new Date('2026-01-01T00:00:00.000Z'),
    description: 'Representative native artifact for local frontend development.',
    name: 'mock-dataset',
    namespace: 'kubeflow-user-example-com',
    type: ArtifactArtifactType.Dataset,
    uri: 's3://mlpipeline/private-artifacts/kubeflow-user-example-com/mock-run/mock-dataset',
    metadata: { _kfp_preview: { version: 1, path: '_kfp_preview.json' } },
  },
  {
    artifact_id: 'mock-model-1',
    name: 'mock-model',
    namespace: 'kubeflow-user-example-com',
    type: ArtifactArtifactType.Model,
    uri: 's3://mlpipeline/private-artifacts/kubeflow-user-example-com/mock-run/mock-model',
    metadata: { _kfp_preview: { version: 2, storage: 'sibling' } },
  },
  ...[
    {
      artifact_id: 'mock-artifact-2',
      name: 'taxi-training-dataset',
      type: ArtifactArtifactType.Dataset,
      description: 'Cleaned taxi trips used to train the fare prediction model.',
      created_at: new Date('2026-01-02T09:15:00.000Z'),
    },
    {
      artifact_id: 'mock-artifact-3',
      name: 'taxi-validation-dataset',
      type: ArtifactArtifactType.Dataset,
      description: 'Held-out taxi trips for evaluating prediction quality.',
      created_at: new Date('2026-01-02T09:20:00.000Z'),
    },
    {
      artifact_id: 'mock-artifact-4',
      name: 'taxi-fare-xgboost',
      type: ArtifactArtifactType.Model,
      description: 'XGBoost fare prediction model trained on the cleaned taxi dataset.',
      created_at: new Date('2026-01-03T14:30:00.000Z'),
    },
    {
      artifact_id: 'mock-artifact-5',
      name: 'taxi-fare-baseline',
      type: ArtifactArtifactType.Model,
      description: 'Baseline regression model for comparing prediction quality.',
      created_at: new Date('2026-01-01T16:45:00.000Z'),
    },
    {
      artifact_id: 'mock-artifact-6',
      name: 'feature-statistics',
      type: ArtifactArtifactType.Artifact,
      description: 'Summary statistics for distance, duration, and passenger-count features.',
      created_at: new Date('2026-01-02T10:00:00.000Z'),
    },
  ].map((artifact) => ({
    ...artifact,
    namespace: 'kubeflow-user-example-com',
    uri: `s3://mlpipeline/private-artifacts/kubeflow-user-example-com/sample/${artifact.name}`,
  })),
];
const mockV2Tasks: V2PipelineTask[] = [
  {
    child_tasks: [
      { name: 'chicago-taxi-trips-dataset', task_id: 'mock-task-producer' },
      { name: 'convert-csv-to-apache-parquet', task_id: 'mock-task-consumer' },
      { name: 'xgboost-train', task_id: 'mock-task-trainer' },
    ],
    create_time: new Date('2026-01-01T00:00:00.000Z'),
    display_name: 'xgboost-sample-pipeline',
    end_time: new Date('2026-01-01T00:03:00.000Z'),
    name: 'root',
    run_id: mockNativeRunId,
    scope_path: 'root',
    state: PipelineTaskTaskState.SUCCEEDED,
    task_id: 'mock-task-root',
    type: PipelineTaskTaskType.ROOT,
  },
  {
    create_time: new Date('2026-01-01T00:00:10.000Z'),
    display_name: 'Chicago taxi trips dataset',
    end_time: new Date('2026-01-01T00:01:00.000Z'),
    name: 'chicago-taxi-trips-dataset',
    outputs: {
      artifacts: [
        {
          artifact_key: 'table',
          artifacts: [mockV2Artifacts[0]],
          type: V2IOType.OUTPUT,
        },
      ],
    },
    parent_task_id: 'mock-task-root',
    pods: [
      {
        name: 'mock-chicago-taxi-trips-dataset-executor',
        type: PipelineTaskTaskPodType.EXECUTOR,
        uid: 'mock-producer-pod-uid',
      },
    ],
    run_id: mockNativeRunId,
    scope_path: 'root.chicago-taxi-trips-dataset',
    state: PipelineTaskTaskState.SUCCEEDED,
    state_history: [
      { state: PipelineTaskTaskState.RUNNING, update_time: new Date('2026-01-01T00:00:10.000Z') },
      { state: PipelineTaskTaskState.SUCCEEDED, update_time: new Date('2026-01-01T00:01:00.000Z') },
    ],
    task_id: 'mock-task-producer',
    type: PipelineTaskTaskType.RUNTIME,
  },
  {
    create_time: new Date('2026-01-01T00:01:05.000Z'),
    display_name: 'Convert CSV to Apache Parquet',
    end_time: new Date('2026-01-01T00:02:00.000Z'),
    inputs: {
      artifacts: [
        {
          artifact_key: 'data',
          artifacts: [mockV2Artifacts[0]],
          producer: { task_name: 'chicago-taxi-trips-dataset' },
          type: V2IOType.TASK_OUTPUT_INPUT,
        },
      ],
    },
    name: 'convert-csv-to-apache-parquet',
    parent_task_id: 'mock-task-root',
    pods: [
      {
        name: 'mock-convert-csv-to-apache-parquet-driver',
        type: PipelineTaskTaskPodType.DRIVER,
        uid: 'mock-consumer-driver-pod-uid',
      },
      {
        name: 'mock-convert-csv-to-apache-parquet-executor',
        type: PipelineTaskTaskPodType.EXECUTOR,
        uid: 'mock-consumer-executor-pod-uid',
      },
    ],
    run_id: mockNativeRunId,
    scope_path: 'root.convert-csv-to-apache-parquet',
    state: PipelineTaskTaskState.SUCCEEDED,
    state_history: [
      { state: PipelineTaskTaskState.RUNNING, update_time: new Date('2026-01-01T00:01:05.000Z') },
      { state: PipelineTaskTaskState.FAILED, update_time: new Date('2026-01-01T00:01:20.000Z') },
      { state: PipelineTaskTaskState.RUNNING, update_time: new Date('2026-01-01T00:01:30.000Z') },
      { state: PipelineTaskTaskState.SUCCEEDED, update_time: new Date('2026-01-01T00:02:00.000Z') },
    ],
    task_id: 'mock-task-consumer',
    type: PipelineTaskTaskType.RUNTIME,
  },
  {
    create_time: new Date('2026-01-01T00:02:05.000Z'),
    display_name: 'XGBoost train (cached)',
    end_time: new Date('2026-01-01T00:02:07.000Z'),
    name: 'xgboost-train',
    outputs: {
      artifacts: [
        {
          artifact_key: 'model',
          artifacts: [mockV2Artifacts[1]],
          type: V2IOType.OUTPUT,
        },
      ],
    },
    parent_task_id: 'mock-task-root',
    run_id: mockNativeRunId,
    scope_path: 'root.xgboost-train',
    state: PipelineTaskTaskState.CACHED,
    state_history: [
      { state: PipelineTaskTaskState.RUNNING, update_time: new Date('2026-01-01T00:02:05.000Z') },
      { state: PipelineTaskTaskState.CACHED, update_time: new Date('2026-01-01T00:02:07.000Z') },
    ],
    task_id: 'mock-task-trainer',
    type: PipelineTaskTaskType.RUNTIME,
  },
];
function getMockRunTasks(runId: string): V2PipelineTask[] {
  if (runId === mockNativeRunId) return mockV2Tasks;
  const run = fixedData.runs.find((run) => run.run_id === runId);
  return run ? sampleRunTasks(run) : [];
}

const mockV2ArtifactTasks: V2ArtifactTask[] = [
  {
    artifact_id: 'mock-model-1',
    id: 'mock-model-task-output',
    key: 'model',
    run_id: mockNativeRunId,
    task_id: 'mock-task-trainer',
    type: V2IOType.OUTPUT,
  },
  {
    artifact_id: 'mock-artifact-1',
    id: 'mock-artifact-task-output',
    key: 'table',
    run_id: mockNativeRunId,
    task_id: 'mock-task-producer',
    type: V2IOType.OUTPUT,
  },
  {
    artifact_id: 'mock-artifact-1',
    id: 'mock-artifact-task-input',
    key: 'data',
    producer: { task_name: 'chicago-taxi-trips-dataset' },
    run_id: mockNativeRunId,
    task_id: 'mock-task-consumer',
    type: V2IOType.TASK_OUTPUT_INPUT,
  },
];

let tensorboardPod = '';

// This is a copy of the BaseResource defined within src/pages/ResourceSelector
interface BaseResource {
  id?: string;
  created_at?: Date;
  description?: string;
  name?: string;
  error?: string;
}

interface V2FilterableResource {
  created_at?: Date;
  display_name?: string;
  name?: string;
  storage_state?: string;
}

function getQueryString(queryParam: unknown): string | undefined {
  if (typeof queryParam === 'string') {
    return queryParam;
  }
  if (Array.isArray(queryParam)) {
    return queryParam.find((value): value is string => typeof value === 'string');
  }
  return undefined;
}

function getQueryIds(queryParam: unknown): string[] {
  const values = Array.isArray(queryParam) ? queryParam : [queryParam];
  return values.flatMap((value) => (typeof value === 'string' ? value.split(',') : []));
}

function getQueryNumber(queryParam: unknown): number | undefined {
  const queryString = getQueryString(queryParam);
  if (queryString === undefined || queryString === '') {
    return undefined;
  }
  const queryNumber = Number(queryString);
  return Number.isNaN(queryNumber) ? undefined : queryNumber;
}

function getDecodedQueryString(queryParam: unknown): string | undefined {
  const queryString = getQueryString(queryParam);
  if (queryString === undefined) {
    return undefined;
  }
  try {
    return decodeURIComponent(queryString);
  } catch {
    return undefined;
  }
}

function getRequiredDecodedQueryString(
  res: Response,
  queryParam: unknown,
  queryParamName: string,
): string | undefined {
  const queryString = getQueryString(queryParam);
  if (queryString === undefined || queryString === '') {
    res.status(400).send(`${queryParamName} argument is required`);
    return undefined;
  }

  let decodedQueryString: string;
  try {
    decodedQueryString = decodeURIComponent(queryString);
  } catch {
    res.status(400).send(`${queryParamName} argument is invalid`);
    return undefined;
  }

  if (decodedQueryString === '') {
    res.status(400).send(`${queryParamName} argument is required`);
    return undefined;
  }

  return decodedQueryString;
}

function getMockBackendFilePath(relativePath: string): string {
  return _path.resolve(process.cwd(), 'mock-backend', relativePath);
}

function sendMockBackendFile(res: Response, relativePath: string): void {
  res.send(fs.readFileSync(getMockBackendFilePath(relativePath), 'utf-8'));
}

function getSortKeyAndOrder(
  defaultSortKey: string,
  queryParam?: string,
): { desc: boolean; key: string } {
  let key = defaultSortKey;
  let desc = false;

  if (queryParam) {
    const keyParts = queryParam.split(' ');
    key = keyParts[0];

    // Check that the key is properly formatted.
    if (
      keyParts.length > 2 ||
      (keyParts.length === 2 && keyParts[1] !== 'asc' && keyParts[1] !== 'desc')
    ) {
      throw new Error(`Invalid sort string: ${queryParam}`);
    }

    desc = keyParts.length === 2 && keyParts[1] === 'desc';
  }
  return { desc, key };
}

// API artifact enums are strings on the wire, but the database filter uses integer values.
const artifactTypeValues: Record<ArtifactArtifactType, number> = {
  TYPE_UNSPECIFIED: 0,
  Artifact: 1,
  Model: 2,
  Dataset: 3,
  HTML: 4,
  Markdown: 5,
  Metric: 6,
  ClassificationMetric: 7,
  SlicedClassificationMetric: 8,
};

function getV2ResourceValue(resource: V2FilterableResource, key: string): unknown {
  if (key === 'type' && 'artifact_id' in resource && 'type' in resource) {
    return artifactTypeValues[resource.type as ArtifactArtifactType];
  }
  if (key === 'name') {
    return resource.name || resource.display_name;
  }
  if (key === 'display_name') {
    return resource.display_name || resource.name;
  }
  return (resource as Record<string, unknown>)[key];
}

function getComparableValue(value: unknown): number | string {
  if (value instanceof Date) {
    return value.getTime();
  }
  if (typeof value === 'number') {
    return value;
  }
  return String(value || '');
}

function sortResources<T>(
  resources: T[],
  defaultSortKey: string,
  queryParam: string | undefined,
  getValue: (resource: T, key: string) => unknown,
): T[] {
  const { desc, key } = getSortKeyAndOrder(defaultSortKey, queryParam);
  return resources.slice().sort((a, b) => {
    const aValue = getComparableValue(getValue(a, key));
    const bValue = getComparableValue(getValue(b, key));
    let result = 0;
    if (aValue < bValue) {
      result = -1;
    }
    if (aValue > bValue) {
      result = 1;
    }
    return result * (desc ? -1 : 1);
  });
}

function sortV2Resources<T extends V2FilterableResource>(
  resources: T[],
  defaultSortKey: string,
  queryParam?: string,
): T[] {
  return sortResources(resources, defaultSortKey, queryParam, getV2ResourceValue);
}

function filterV2Resources<T extends V2FilterableResource>(
  resources: T[],
  filterString?: string,
): T[] {
  if (!filterString) {
    return resources;
  }
  const filter: V2Filter = JSON.parse(decodeURIComponent(filterString));
  return ((filter && filter.predicates) || []).reduce((filteredResources, predicate) => {
    const key = predicate.key || '';
    const stringValue = predicate.string_value || '';
    switch (predicate.operation) {
      case V2PredicateOperation.GREATER_THAN_EQUALS:
        if (!predicate.timestamp_value) throw new Error('Timestamp is required for date filtering');
        return filteredResources.filter(
          (resource) =>
            new Date(String(getV2ResourceValue(resource, key))).getTime() >=
            new Date(predicate.timestamp_value!).getTime(),
        );
      case V2PredicateOperation.IN: {
        const values = predicate.int_values?.values || predicate.string_values?.values || [];
        return filteredResources.filter((resource) =>
          values.some((value) => value === getV2ResourceValue(resource, key)),
        );
      }
      case V2PredicateOperation.EQUALS:
        return filteredResources.filter(
          (resource) => String(getV2ResourceValue(resource, key) || '') === stringValue,
        );
      case V2PredicateOperation.NOT_EQUALS:
        return filteredResources.filter(
          (resource) => String(getV2ResourceValue(resource, key) || '') !== stringValue,
        );
      case V2PredicateOperation.IS_SUBSTRING:
        return filteredResources.filter((resource) =>
          String(getV2ResourceValue(resource, key) || '')
            .toLocaleLowerCase()
            .includes(stringValue.toLocaleLowerCase()),
        );
      default:
        throw new Error(`Operation: ${predicate.operation} is not yet supported by the mock API`);
    }
  }, resources);
}

function getPage<T>(
  resources: T[],
  pageTokenQueryParam: unknown,
  pageSizeQueryParam: unknown,
): { nextPageToken: string; page: T[] } {
  const start = getQueryNumber(pageTokenQueryParam) || 0;
  const end = start + (getQueryNumber(pageSizeQueryParam) || 20);
  return {
    nextPageToken: end < resources.length ? end + '' : '',
    page: resources.slice(start, end),
  };
}

function getV2PipelineVersions(pipelineId: string): V2PipelineVersion[] {
  return fixedData.versions.filter((version) => version.pipeline_id === pipelineId);
}
function getV2PipelineVersion(pipelineId: string, versionId: string) {
  return getV2PipelineVersions(pipelineId).find(
    (version) => version.pipeline_version_id === versionId,
  );
}

// tslint:disable-next-line:no-default-export
export default (app: express.Application) => {
  app.use((req, _, next) => {
    // tslint:disable-next-line:no-console
    console.info(req.method + ' ' + req.originalUrl);
    next();
  });

  registerTensorboardProxy(app as any);

  app.set('json spaces', 2);
  app.use(express.json());

  app.get(v2Prefix + '/healthz', (_, res) => {
    res.header('Content-Type', 'application/json');
    res.send({
      apiServerCommitHash: 'd3c4add0a95e930c70a330466d0923827784eb9a',
      apiServerMultiUser: false,
      apiServerReady: true,
      buildDate: 'Wed Jan 9 19:40:24 UTC 2019',
      frontendCommitHash: '8efb2fcff9f666ba5b101647e909dc9c6889cecb',
      pipelineStore: 'database',
    });
  });

  app.get(v2Prefix + '/experiments', (req, res) => {
    res.header('Content-Type', 'application/json');
    const experiments = sortV2Resources(
      filterV2Resources(
        fixedData.experiments.map((experiment) => {
          const runTimes = fixedData.runs
            .filter((run) => run.experiment_id === experiment.experiment_id && run.created_at)
            .map((run) => new Date(run.created_at!).getTime());
          return {
            ...experiment,
            last_run_created_at: runTimes.length ? new Date(Math.max(...runTimes)) : undefined,
          };
        }),
        getQueryString(req.query.filter),
      ),
      ExperimentSortKeys.NAME,
      getQueryString(req.query.sort_by),
    );
    const page = getPage(experiments, req.query.page_token, req.query.page_size);
    const response: V2ListExperimentsResponse = {
      experiments: page.page,
      next_page_token: page.nextPageToken,
      total_size: experiments.length,
    };

    res.json(response);
  });

  app.get(v2Prefix + '/experiments/:eid', (req, res) => {
    res.header('Content-Type', 'application/json');
    const experiment = fixedData.experiments.find((exp) => exp.experiment_id === req.params.eid);
    if (!experiment) {
      res.status(404).send(`No experiment was found with ID: ${req.params.eid}`);
      return;
    }
    res.json(experiment);
  });

  app.get(v2Prefix + '/pipelines', (req, res) => {
    res.header('Content-Type', 'application/json');
    const pipelines = sortV2Resources(
      filterV2Resources(fixedData.pipelines, getQueryString(req.query.filter)),
      PipelineSortKeys.CREATED_AT,
      getQueryString(req.query.sort_by),
    );
    const page = getPage(pipelines, req.query.page_token, req.query.page_size);
    const response: V2ListPipelinesResponse = {
      next_page_token: page.nextPageToken,
      pipelines: page.page,
      total_size: pipelines.length,
    };

    res.json(response);
  });

  app.get(v2Prefix + '/pipelines/:pid', (req, res) => {
    res.header('Content-Type', 'application/json');
    const pipeline = fixedData.pipelines.find(
      (candidate) => candidate.pipeline_id === req.params.pid,
    );
    if (!pipeline) {
      res.status(404).send(`No pipeline was found with ID: ${req.params.pid}`);
      return;
    }
    res.json(pipeline);
  });

  app.get<{ pid: string }>(v2Prefix + '/pipelines/:pid/versions', (req, res) => {
    res.header('Content-Type', 'application/json');
    const versions = sortV2Resources(
      filterV2Resources(getV2PipelineVersions(req.params.pid), getQueryString(req.query.filter)),
      PipelineVersionSortKeys.CREATED_AT,
      getQueryString(req.query.sort_by),
    );
    const page = getPage(versions, req.query.page_token, req.query.page_size);
    const response: V2ListPipelineVersionsResponse = {
      next_page_token: page.nextPageToken,
      pipeline_versions: page.page,
      total_size: versions.length,
    };

    res.json(response);
  });

  app.get<{ pid: string; pvid: string }>(
    v2Prefix + '/pipelines/:pid/versions/:pvid',
    (req, res) => {
      res.header('Content-Type', 'application/json');
      const version = getV2PipelineVersion(req.params.pid, req.params.pvid);
      if (!version) {
        res.status(404).send(`No pipeline version was found with ID: ${req.params.pvid}`);
        return;
      }
      res.json(version);
    },
  );

  app.get(v2Prefix + '/runs', (req, res) => {
    res.header('Content-Type', 'application/json');
    let runs = fixedData.runs;
    const experimentId = getQueryString(req.query.experiment_id);
    if (experimentId) {
      runs = runs.filter((run) => run.experiment_id === experimentId);
    }
    runs = sortV2Resources(
      filterV2Resources(runs, getQueryString(req.query.filter)),
      RunSortKeys.CREATED_AT,
      getQueryString(req.query.sort_by),
    );
    const page = getPage(runs, req.query.page_token, req.query.page_size);
    const response: V2ListRunsResponse = {
      next_page_token: page.nextPageToken,
      runs: page.page,
      total_size: runs.length,
    };

    res.json(response);
  });

  app.get(v2Prefix + '/runs/:rid', (req, res) => {
    res.header('Content-Type', 'application/json');
    const run = fixedData.runs.find((runDetail) => runDetail.run_id === req.params.rid);
    if (!run) {
      res.status(404).send('Cannot find a run with id: ' + req.params.rid);
      return;
    }
    res.json(run);
  });

  app.get(v2Prefix + '/runs/:rid/tasks/:taskId', (req, res) => {
    const task = getMockRunTasks(getQueryString(req.params.rid) || '').find(
      (task) => task.task_id === req.params.taskId,
    );
    if (!task) {
      res
        .status(404)
        .type('text/plain')
        .send(`No task was found with ID: ${req.params.taskId} in run: ${req.params.rid}`);
      return;
    }
    res.json(task);
  });

  app.get(v2Prefix + '/runs/:rid/tasks', (req, res) => {
    res.json({ tasks: getMockRunTasks(getQueryString(req.params.rid) || '') });
  });

  app.get(v2Prefix + '/artifacts', (req, res) => {
    const namespace = getQueryString(req.query.namespace);
    const artifacts = sortV2Resources(
      filterV2Resources(
        mockV2Artifacts.filter((artifact) => !namespace || artifact.namespace === namespace),
        getQueryString(req.query.filter),
      ),
      'created_at',
      getQueryString(req.query.sort_by),
    );
    const page = getPage(artifacts, req.query.page_token, req.query.page_size);
    res.json({
      artifacts: page.page,
      total_size: artifacts.length,
      next_page_token: page.nextPageToken,
    });
  });

  app.get(v2Prefix + '/artifacts/:artifactId', (req, res) => {
    const runtimeArtifacts = fixedData.runs
      .flatMap(sampleRunTasks)
      .flatMap((task) => task.outputs?.artifacts?.flatMap((group) => group.artifacts || []) || []);
    const artifact = [...mockV2Artifacts, ...runtimeArtifacts].find(
      (candidate) => candidate.artifact_id === req.params.artifactId,
    );
    if (!artifact) {
      res
        .status(404)
        .type('text/plain')
        .send(`No artifact was found with ID: ${req.params.artifactId}`);
      return;
    }
    res.json(artifact);
  });

  app.get(v2Prefix + '/artifact_tasks', (req, res) => {
    const artifactIds = getQueryIds(req.query.artifact_ids);
    const taskIds = getQueryIds(req.query.task_ids);
    const runtimeTasks: V2ArtifactTask[] = fixedData.runs.flatMap(sampleRunTasks).flatMap((task) =>
      (['inputs', 'outputs'] as const).flatMap(
        (direction) =>
          task[direction]?.artifacts?.flatMap(
            (group) =>
              group.artifacts?.map((artifact) => ({
                id: `${task.task_id}-${direction}-${group.artifact_key}-${artifact.artifact_id}`,
                artifact_id: artifact.artifact_id,
                run_id: task.run_id,
                task_id: task.task_id,
                key: group.artifact_key,
                type: direction === 'outputs' ? V2IOType.OUTPUT : V2IOType.TASK_OUTPUT_INPUT,
              })) || [],
          ) || [],
      ),
    );
    res.json({
      artifact_tasks: [...mockV2ArtifactTasks, ...runtimeTasks].filter(
        (task) =>
          (!artifactIds.length || artifactIds.includes(task.artifact_id || '')) &&
          (!taskIds.length || taskIds.includes(task.task_id || '')),
      ),
    });
  });

  app.get(v2Prefix + '/recurringruns', (req, res) => {
    res.header('Content-Type', 'application/json');
    let recurringRuns = fixedData.recurringRuns;
    const experimentId = getQueryString(req.query.experiment_id);
    if (experimentId) {
      recurringRuns = recurringRuns.filter(
        (recurringRun) => recurringRun.experiment_id === experimentId,
      );
    }
    recurringRuns = sortV2Resources(
      filterV2Resources(recurringRuns, getQueryString(req.query.filter)),
      JobSortKeys.CREATED_AT,
      getQueryString(req.query.sort_by),
    );
    const page = getPage(recurringRuns, req.query.page_token, req.query.page_size);
    const response: V2ListRecurringRunsResponse = {
      next_page_token: page.nextPageToken,
      recurringRuns: page.page,
      total_size: recurringRuns.length,
    };

    res.json(response);
  });

  app.get(v2Prefix + '/recurringruns/:rid', (req, res) => {
    res.header('Content-Type', 'application/json');
    const recurringRun = fixedData.recurringRuns.find(
      (job) => job.recurring_run_id === req.params.rid,
    );
    if (!recurringRun) {
      res.status(404).send(`No recurring run was found with ID: ${req.params.rid}`);
      return;
    }
    res.json(recurringRun);
  });

  app.get('/hub/', (_, res) => {
    res.sendStatus(200);
  });

  app.get('/artifacts/:artifactId/preview', (req, res) => {
    const preview =
      req.params.artifactId === 'mock-artifact-1'
        ? datasetPreview
        : req.params.artifactId === 'mock-model-1'
          ? modelPreview
          : undefined;
    if (!preview) {
      res.status(404).send('No preview is enabled for this artifact.');
      return;
    }
    res.set('Cache-Control', 'no-store').json(preview);
  });

  app.get('/artifacts/get', (req, res) => {
    const key = getRequiredDecodedQueryString(res, req.query.key, 'key');
    if (!key) {
      return;
    }
    if (key.startsWith('review-executor-logs/')) {
      for (const run of fixedData.runs) {
        for (const task of sampleRunTasks(run)) {
          const archive = task.outputs?.artifacts
            ?.flatMap((group) => group.artifacts || [])
            .find((artifact) => artifact.uri === `s3://mlpipeline/${key}`);
          if (archive) {
            const attempt = Number(key.match(/executor-logs-(\d+)$/)![1]);
            res.type('text/plain').send(sampleRetryTaskLogs(task, run, attempt));
            return;
          }
        }
      }
      res.status(404).send('Executor log archive not found. Select an available log source.');
      return;
    }
    if (key.startsWith('review-driver-logs/')) {
      for (const run of fixedData.runs) {
        const task = sampleRunTasks(run).find(
          (task) =>
            task.task_id === key.slice('review-driver-logs/'.length) &&
            !!task.status_metadata?.custom_properties?.driver_logs_uri,
        );
        if (task) {
          res.type('text/plain').send(sampleDriverLogs(task, run.namespace || 'kubeflow'));
          return;
        }
      }
      res
        .status(404)
        .send('Driver log fixture not found. Select a task with available driver logs.');
      return;
    }
    res.header('Content-Type', 'application/json');
    if (key.endsWith('roc.csv')) {
      sendMockBackendFile(res, rocDataPath);
    } else if (key.endsWith('roc2.csv')) {
      sendMockBackendFile(res, rocDataPath2);
    } else if (key.endsWith('confusion_matrix.csv')) {
      sendMockBackendFile(res, confusionMatrixPath);
    } else if (key.endsWith('table.csv')) {
      sendMockBackendFile(res, tableDataPath);
    } else if (key.endsWith('hello-world.html')) {
      sendMockBackendFile(res, helloWorldHtmlPath);
    } else if (key.endsWith('hello-world-big.html')) {
      sendMockBackendFile(res, helloWorldBigHtmlPath);
    } else if (key === 'analysis') {
      sendMockBackendFile(res, confusionMatrixMetadataJsonPath);
    } else if (key === 'analysis2') {
      sendMockBackendFile(res, confusionMatrixMetadataJsonPath);
    } else if (key === 'model') {
      sendMockBackendFile(res, rocMetadataJsonPath);
    } else if (key === 'model2') {
      sendMockBackendFile(res, rocMetadataJsonPath2);
    } else {
      // TODO: what does production return here?
      res.send('dummy file for key: ' + key);
    }
  });

  app.get('/apps/tensorboard', (req, res) => {
    res.send({ proxyPath: tensorboardPod, tfVersion: '', image: '' });
  });

  app.post('/apps/tensorboard', (req, res) => {
    tensorboardPod = 'apps/tensorboard/proxy/mock-token/';
    setTimeout(() => {
      res.send(tensorboardPod);
    }, 1000);
  });

  app.get('/k8s/pod/logs', (req, res) => {
    const podName = getRequiredDecodedQueryString(res, req.query.podname, 'podname');
    if (!podName) {
      return;
    }
    if (podName === 'json-12abc') {
      res.status(404).send('pod not found');
      return;
    }
    if (podName === 'coinflip-recursive-q7dqb-3721646052') {
      res.status(500).send('Failed to retrieve log');
      return;
    }
    for (const run of fixedData.runs) {
      const task = sampleRunTasks(run).find((task) =>
        task.pods?.some((pod) => pod.type === 'EXECUTOR' && pod.name === podName),
      );
      if (task) {
        res
          .type('text/plain')
          .send(
            podName === `${task.task_id}-executor-attempt-0`
              ? sampleRetryTaskLogs(task, run, 0)
              : sampleTaskLogs(task, run),
          );
        return;
      }
    }
    if (podName.startsWith('sample-run-')) {
      res.status(404).send('No executor logs are available for this sample task.');
      return;
    }
    const shortLog = fs.readFileSync('./mock-backend/shortlog.txt', 'utf-8');
    const longLog = fs.readFileSync('./mock-backend/longlog.txt', 'utf-8');
    const log = podName === 'coinflip-recursive-q7dqb-3466727817' ? longLog : shortLog;
    setTimeout(() => {
      res.send(log);
    }, 300);
  });

  // Uncomment this instead to test 404 endpoints.
  // app.get('/system/cluster-name', (_, res) => {
  //   res.status(404).send('404 Not Found');
  // });
  // app.get('/system/project-id', (_, res) => {
  //   res.status(404).send('404 Not Found');
  // });
  app.get('/system/cluster-name', (_, res) => {
    res.send('mock-cluster-name');
  });
  app.get('/system/project-id', (_, res) => {
    res.send('mock-project-id');
  });

  app.all(/^\/apis\/v2(?:\/.*)?$/i, (req, res) => {
    res.status(404).send('Bad request endpoint.');
  });
};
