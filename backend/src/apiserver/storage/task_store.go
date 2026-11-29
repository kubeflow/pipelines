// Copyright 2021 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.package storage

package storage

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	sq "github.com/Masterminds/squirrel"
	"github.com/golang/glog"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/apiserver/list"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const tableName = "tasks"

var taskColumns = []string{
	"UUID",
	"Namespace",
	"RunUUID",
	"pods",
	"CreatedAtInSec",
	"StartedInSec",
	"FinishedInSec",
	"Fingerprint",
	"Name",
	"DisplayName",
	"ParentTaskUUID",
	"State",
	"StatusMetadata",
	"StateHistory",
	"InputParameters",
	"OutputParameters",
	"Type",
	"TypeAttrs",
	"ScopePath",
	"LogicalKey",
	"DriverRetryGeneration",
	"DriverRetryAttempt",
	"DriverStoppedGeneration",
	"DriverCheckpoint",
	"DriverCachedOutputs",
	"LifecycleMessage",
	"LifecycleCategory",
}

// Bulk reads retain column order while omitting private recovery payloads.
func taskColumnsWithoutRecovery(q func(string) string) []string {
	columns := dialect.QuoteAll(q, taskColumns)
	for i, column := range taskColumns {
		if column == "DriverCheckpoint" || column == "DriverCachedOutputs" {
			columns[i] = "NULL AS " + q(column)
		}
	}
	return columns
}

// Ensure TaskStore implements TaskStoreInterface
var _ TaskStoreInterface = (*TaskStore)(nil)

type TaskStoreInterface interface {
	// CreateTask Create a task entry in the database.
	CreateTask(task *model.Task) (*model.Task, error)

	// FindTaskByLogicalIdentity returns an existing runtime task for the same
	// logical pipeline node when one already exists.
	FindTaskByLogicalIdentity(task *model.Task) (*model.Task, error)

	// GetTask Fetches a task with a given id.
	GetTask(id string) (*model.Task, error)

	// ListTasks Fetches tasks for given filtering and listing options.
	ListTasks(filterContext *model.FilterContext, opts *list.Options) ([]*model.Task, int, string, error)

	// ListChildTasksByParentAndRun fetches child tasks for a specific parent task scoped to a run.
	ListChildTasksByParentAndRun(parentTaskID, runID string, opts *list.Options) ([]*model.Task, int, string, error)

	// UpdateTask Updates an existing task entry in the database.
	UpdateTask(new *model.Task) (*model.Task, error)

	// UpdateTaskIfAttempt behaves like UpdateTask but only applies the update while the stored task
	// is still the attempt the caller has evidence about: in the guard's state, with the guard's
	// executor pod as its latest executor pod. Both checks share one row lock with the write, so
	// neither a report that moved the task on first nor a retry that reset it is overwritten.
	// applied is false, with no error, when the guard does not hold.
	UpdateTaskIfAttempt(guard TaskAttemptGuard, new *model.Task) (updated *model.Task, applied bool, err error)

	// ResetTasksForRetry clears attempt-local state so retried tasks can resume
	// from a clean RUNNING attempt while preserving task history.
	ResetTasksForRetry(runID string, generation int64, taskIDs []string) error

	// FinalizeStoppedDriver closes unfinished state when Argo stops driver retries.
	FinalizeStoppedDriver(runID string, generation int64, taskName, parentTaskID string, iterationIndex *int64) error

	// GetChildTasks Fetches all child tasks for a given task UUID.
	GetChildTasks(taskID string) ([]*model.Task, error)

	// GetChildTasksByParentIDs fetches child task summaries for a batch of parent task IDs.
	GetChildTasksByParentIDs(parentTaskIDs []string) (map[string][]*model.Task, error)

	// GetTasksByIDs fetches a batch of tasks keyed by task ID without hydrating artifacts.
	GetTasksByIDs(taskIDs []string) (map[string]*model.Task, error)

	// GetTaskCountsForRuns fetches task counts keyed by run ID.
	GetTaskCountsForRuns(runIDs []string) (map[string]int, error)

	// FindLatestCachedTask returns the newest succeeded task for a fingerprint.
	FindLatestCachedTask(namespace, fingerprint string) (*model.Task, error)
}

type TaskStore struct {
	dbDialect dialect.DBDialect
	db        *sql.DB
	time      util.TimeInterface
	uuid      util.UUIDGeneratorInterface
}

// NewTaskStore creates a new TaskStore.
func NewTaskStore(db *sql.DB, time util.TimeInterface, uuid util.UUIDGeneratorInterface, d dialect.DBDialect) *TaskStore {
	return &TaskStore{
		dbDialect: d,
		db:        db,
		time:      time,
		uuid:      uuid,
	}
}

// nilOrLargeText converts a *model.LargeText pointer to an interface{} suitable for SQL:
// nil pointer → nil (SQL NULL), non-nil pointer → the string value.
func nilOrLargeText(lm *model.LargeText) interface{} {
	if lm == nil {
		return nil
	}
	return string(*lm)
}

func nilOrString(value *string) interface{} {
	if value == nil || *value == "" {
		return nil
	}
	return *value
}

// scanTaskRow scans a single row into a model.Task. It expects the column order to match taskColumns.
func scanTaskRow(rowscanner interface{ Scan(dest ...any) error }) (*model.Task, error) {
	var uuid, namespace, runUUID, fingerprint string
	var name, displayName, parentTaskID, pods, statusMetadata, stateHistory, inputParams, outputParams, typeAttrs, scopePath, logicalKey sql.NullString
	var createdAtInSec, startedInSec, finishedInSec sql.NullInt64
	var taskState, taskType int32
	var driverGeneration, driverAttempt, driverStoppedGeneration *int64
	var driverCheckpoint, driverCachedOutputs *string
	var lifecycleMessage, lifecycleCategory sql.NullString
	if err := rowscanner.Scan(
		&uuid,
		&namespace,
		&runUUID,
		&pods,
		&createdAtInSec,
		&startedInSec,
		&finishedInSec,
		&fingerprint,
		&name,
		&displayName,
		&parentTaskID,
		&taskState,
		&statusMetadata,
		&stateHistory,
		&inputParams,
		&outputParams,
		&taskType,
		&typeAttrs,
		&scopePath,
		&logicalKey,
		&driverGeneration,
		&driverAttempt,
		&driverStoppedGeneration,
		&driverCheckpoint,
		&driverCachedOutputs,
		&lifecycleMessage,
		&lifecycleCategory,
	); err != nil {
		return nil, err
	}
	var statusMetadataNew model.JSONData
	if statusMetadata.Valid {
		if err := json.Unmarshal([]byte(statusMetadata.String), &statusMetadataNew); err != nil {
			return nil, err
		}
	}
	var stateHistoryNew model.JSONSlice
	if stateHistory.Valid {
		if err := json.Unmarshal([]byte(stateHistory.String), &stateHistoryNew); err != nil {
			return nil, err
		}
	}
	var podsNew model.JSONSlice
	if pods.Valid {
		if err := json.Unmarshal([]byte(pods.String), &podsNew); err != nil {
			return nil, err
		}
	}
	var lifecycleMessagePtr *model.LargeText
	if lifecycleMessage.Valid {
		lm := model.LargeText(lifecycleMessage.String)
		lifecycleMessagePtr = &lm
	}
	var lifecycleCategoryPtr *string
	if lifecycleCategory.Valid {
		category := lifecycleCategory.String
		lifecycleCategoryPtr = &category
	}
	var inputParameters model.JSONSlice
	if inputParams.Valid {
		if err := json.Unmarshal([]byte(inputParams.String), &inputParameters); err != nil {
			return nil, err
		}
	}
	var outputParameters model.JSONSlice
	if outputParams.Valid {
		if err := json.Unmarshal([]byte(outputParams.String), &outputParameters); err != nil {
			return nil, err
		}
	}
	var typeAttrsData model.JSONData
	if typeAttrs.Valid {
		if err := json.Unmarshal([]byte(typeAttrs.String), &typeAttrsData); err != nil {
			return nil, err
		}
	}
	var scopePathStr string
	if scopePath.Valid {
		scopePathStr = scopePath.String
	}
	var parentTaskIDNew *string
	if parentTaskID.Valid {
		parentTaskIDNew = &parentTaskID.String
	}
	var logicalKeyNew *string
	if logicalKey.Valid {
		logicalKeyNew = &logicalKey.String
	}
	return &model.Task{
		UUID:                    uuid,
		Namespace:               namespace,
		RunUUID:                 runUUID,
		Pods:                    podsNew,
		CreatedAtInSec:          createdAtInSec.Int64,
		StartedInSec:            startedInSec.Int64,
		FinishedInSec:           finishedInSec.Int64,
		Fingerprint:             fingerprint,
		Name:                    name.String,
		DisplayName:             displayName.String,
		ParentTaskUUID:          parentTaskIDNew,
		State:                   model.TaskStatus(taskState),
		StatusMetadata:          statusMetadataNew,
		StateHistory:            stateHistoryNew,
		InputParameters:         inputParameters,
		OutputParameters:        outputParameters,
		Type:                    model.TaskType(taskType),
		TypeAttrs:               typeAttrsData,
		ScopePath:               scopePathStr,
		LogicalKey:              logicalKeyNew,
		DriverRetryGeneration:   driverGeneration,
		DriverRetryAttempt:      driverAttempt,
		DriverStoppedGeneration: driverStoppedGeneration,
		DriverCheckpoint:        driverCheckpoint,
		DriverCachedOutputs:     driverCachedOutputs,
		LifecycleMessage:        lifecycleMessagePtr,
		LifecycleCategory:       lifecycleCategoryPtr,
	}, nil
}

// hydrateArtifactsForTasks fills InputArtifactsHydrated and OutputArtifactsHydrated for provided tasks by
// querying artifact_tasks joined with artifacts. It uses TaskID IN (...) to limit scope.
// The helper clears previously hydrated transient slices first so repeated hydration is idempotent.
func hydrateArtifactsForTasks(db *sql.DB, tasks []*model.Task, d dialect.DBDialect) error {
	q := d.QuoteIdentifier
	qb := d.QueryBuilder()
	if len(tasks) == 0 {
		return nil
	}
	// Build map and list of task IDs
	taskByID := make(map[string]*model.Task, len(tasks))
	taskIDs := make([]string, 0, len(tasks))
	for _, t := range tasks {
		if t == nil || t.UUID == "" {
			continue
		}
		if _, ok := taskByID[t.UUID]; !ok {
			taskByID[t.UUID] = t
			taskIDs = append(taskIDs, t.UUID)
		}
		t.InputArtifactsHydrated = nil
		t.OutputArtifactsHydrated = nil
	}
	if len(taskIDs) == 0 {
		return nil
	}

	// Query artifact links for these tasks
	sqlStr, args, err := qb.
		Select(
			q("artifact_tasks")+"."+q("TaskID"),
			q("artifact_tasks")+"."+q("Type"),
			q("artifact_tasks")+"."+q("Producer"),
			q("artifact_tasks")+"."+q("ArtifactKey"),
			q("artifact_tasks")+"."+q("Iteration"),
			q("artifacts")+"."+q("UUID"),
			q("artifacts")+"."+q("Namespace"),
			q("artifacts")+"."+q("Type"),
			q("artifacts")+"."+q("URI"),
			q("artifacts")+"."+q("Name"),
			q("artifacts")+"."+q("Description"),
			q("artifacts")+"."+q("CreatedAtInSec"),
			q("artifacts")+"."+q("LastUpdateInSec"),
			q("artifacts")+"."+q("Metadata"),
			q("artifacts")+"."+q("NumberValue"),
		).
		From(q("artifact_tasks")).
		Join(q("artifacts")+" ON "+q("artifact_tasks")+"."+q("ArtifactID")+" = "+q("artifacts")+"."+q("UUID")).
		Where(sq.Eq{q("artifact_tasks") + "." + q("TaskID"): taskIDs}).
		OrderBy(
			q("artifact_tasks")+"."+q("TaskID")+" ASC",
			q("artifact_tasks")+"."+q("Type")+" ASC",
			q("artifact_tasks")+"."+q("ArtifactKey")+" ASC",
			q("artifact_tasks")+"."+q("Iteration")+" ASC",
			q("artifact_tasks")+"."+q("ArtifactID")+" ASC",
		).
		ToSql()
	if err != nil {
		return err
	}

	rows, err := db.Query(sqlStr, args...)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var taskID string
		var linkType sql.NullInt32
		var producer sql.NullString
		var key string
		var iteration int64
		var artUUID, artNamespace, artName string
		var artDescription sql.NullString
		var artType sql.NullInt32
		var createdAt, updatedAt sql.NullInt64
		var metadata, artURI sql.NullString
		var numberValue sql.NullFloat64

		if err := rows.Scan(&taskID, &linkType, &producer, &key, &iteration,
			&artUUID, &artNamespace, &artType, &artURI, &artName, &artDescription, &createdAt, &updatedAt, &metadata, &numberValue); err != nil {
			return err
		}

		task := taskByID[taskID]
		if task == nil {
			continue
		}

		var metaMap model.JSONData
		if metadata.Valid {
			if err := json.Unmarshal([]byte(metadata.String), &metaMap); err != nil {
				return err
			}
		}
		mArtifact := &model.Artifact{
			UUID:            artUUID,
			Namespace:       artNamespace,
			Type:            model.ArtifactType(artType.Int32),
			Name:            artName,
			CreatedAtInSec:  createdAt.Int64,
			LastUpdateInSec: updatedAt.Int64,
			Metadata:        metaMap,
		}
		if artURI.Valid {
			mArtifact.URI = &artURI.String
		}
		if artDescription.Valid {
			mArtifact.Description = artDescription.String
		}
		if numberValue.Valid {
			mArtifact.NumberValue = &numberValue.Float64
		}

		// Parse producer JSON to IOProducer using protobuf-aware decoding
		var producerProto *model.IOProducer
		if producer.Valid && producer.String != "" {
			var producerData model.JSONData
			if err := json.Unmarshal([]byte(producer.String), &producerData); err == nil {
				apiProducer, decodeErr := model.JSONDataToProtoMessage(producerData, func() *apiv2.IOProducer {
					return &apiv2.IOProducer{}
				})
				if decodeErr == nil && apiProducer != nil {
					producerProto = &model.IOProducer{
						TaskName:  apiProducer.GetTaskName(),
						Iteration: apiProducer.Iteration,
					}
				} else {
					// Fallback: extract manually for backward compatibility
					producerProto = &model.IOProducer{}
					if taskName, ok := producerData["taskName"].(string); ok {
						producerProto.TaskName = taskName
					}
					if iterVal, ok := producerData["iteration"].(float64); ok {
						iterInt := int64(iterVal)
						producerProto.Iteration = &iterInt
					}
				}
			}
		}

		// The artifact_tasks.Iteration column is authoritative when set.
		if iteration != model.ArtifactTaskNoIteration {
			if producerProto == nil {
				producerProto = &model.IOProducer{}
			}
			producerProto.Iteration = &iteration
		}

		h := model.TaskArtifactHydrated{
			Value:    mArtifact,
			Producer: producerProto,
			Key:      key,
			Type:     apiv2.IOType(linkType.Int32),
		}

		isOutput, err := iOTypeIsOutput(apiv2.IOType(linkType.Int32))
		if err != nil {
			return err
		}
		if isOutput {
			task.OutputArtifactsHydrated = append(task.OutputArtifactsHydrated, h)
		} else {
			task.InputArtifactsHydrated = append(task.InputArtifactsHydrated, h)
		}
	}
	return rows.Err()
}

func iOTypeIsOutput(ioType apiv2.IOType) (bool, error) {
	switch ioType {
	case apiv2.IOType_OUTPUT,
		apiv2.IOType_ITERATOR_OUTPUT,
		apiv2.IOType_ONE_OF_OUTPUT,
		apiv2.IOType_TASK_FINAL_STATUS_OUTPUT:
		return true, nil
	case apiv2.IOType_COMPONENT_INPUT,
		apiv2.IOType_COLLECTED_INPUTS,
		apiv2.IOType_TASK_OUTPUT_INPUT,
		apiv2.IOType_RUNTIME_VALUE_INPUT,
		apiv2.IOType_ITERATOR_INPUT,
		apiv2.IOType_ITERATOR_INPUT_RAW,
		apiv2.IOType_COMPONENT_DEFAULT_INPUT:
		return false, nil
	default:
		return false, fmt.Errorf("unknown IOType %v", ioType)
	}
}

func (s *TaskStore) scanRows(rows *sql.Rows) ([]*model.Task, error) {
	var tasks []*model.Task
	for rows.Next() {
		t, err := scanTaskRow(rows)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return tasks, nil
}

func taskIterationIndex(typeAttrs model.JSONData) (*int64, error) {
	if typeAttrs == nil {
		return nil, nil
	}
	rawValue, ok := typeAttrs["iterationIndex"]
	if !ok || rawValue == nil {
		return nil, nil
	}
	switch value := rawValue.(type) {
	case float64:
		iterationIndex := int64(value)
		return &iterationIndex, nil
	case int64:
		iterationIndex := value
		return &iterationIndex, nil
	case int:
		iterationIndex := int64(value)
		return &iterationIndex, nil
	case string:
		parsedIterationIndex, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return nil, err
		}
		return &parsedIterationIndex, nil
	default:
		return nil, fmt.Errorf("unexpected iterationIndex type %T", value)
	}
}

func normalizedParentTaskUUID(parentTaskUUID *string) string {
	if parentTaskUUID == nil {
		return ""
	}
	return *parentTaskUUID
}

func taskLogicalKey(task *model.Task) (*string, error) {
	if task == nil || task.RunUUID == "" || task.ScopePath == "" || task.Name == "" || task.Type == 0 {
		return nil, nil
	}
	iterationIndex, err := taskIterationIndex(task.TypeAttrs)
	if err != nil {
		return nil, err
	}
	var logicalIdentity bytes.Buffer
	for _, value := range []string{
		task.RunUUID,
		normalizedParentTaskUUID(task.ParentTaskUUID),
		task.ScopePath,
		task.Name,
	} {
		if err := writeLengthPrefixedString(&logicalIdentity, value); err != nil {
			return nil, err
		}
	}
	if err := binary.Write(&logicalIdentity, binary.BigEndian, int32(task.Type)); err != nil {
		return nil, err
	}
	if err := writeOptionalInt64(&logicalIdentity, iterationIndex); err != nil {
		return nil, err
	}
	digest := sha256.Sum256(logicalIdentity.Bytes())
	logicalKey := hex.EncodeToString(digest[:])
	return &logicalKey, nil
}

func writeLengthPrefixedString(buffer *bytes.Buffer, value string) error {
	if err := binary.Write(buffer, binary.BigEndian, uint32(len(value))); err != nil {
		return err
	}
	_, err := buffer.WriteString(value)
	return err
}

func writeOptionalInt64(buffer *bytes.Buffer, value *int64) error {
	if value == nil {
		return buffer.WriteByte(0)
	}
	if err := buffer.WriteByte(1); err != nil {
		return err
	}
	return binary.Write(buffer, binary.BigEndian, *value)
}

type taskWriteExecutor interface {
	QueryRow(query string, args ...any) *sql.Row
	Exec(query string, args ...any) (sql.Result, error)
}

func (s *TaskStore) findTaskByLogicalKey(logicalKey string) (*model.Task, error) {
	return s.findTaskByLogicalKeyWithExecutor(s.db, logicalKey, false)
}

func (s *TaskStore) findTaskByLogicalKeyWithExecutor(db taskWriteExecutor, logicalKey string, lock bool) (*model.Task, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	rowSQL, rowArgs, err := qb.
		Select(dialect.QuoteAll(q, taskColumns)...).
		From(q(tableName)).
		Where(sq.Eq{q("LogicalKey"): logicalKey}).
		ToSql()
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to create logical task key query: %v", err.Error())
	}
	if lock {
		rowSQL = s.dbDialect.SelectForUpdate(rowSQL)
	}
	task, err := scanTaskRow(db.QueryRow(rowSQL, rowArgs...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to scan logical task key result: %v", err.Error())
	}
	return task, nil
}

func (s *TaskStore) FindTaskByLogicalIdentity(task *model.Task) (*model.Task, error) {
	logicalKey, err := taskLogicalKey(task)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to build logical task identity")
	}
	if logicalKey == nil {
		return nil, nil
	}
	return s.findTaskByLogicalKey(*logicalKey)
}

func (s *TaskStore) CreateTask(task *model.Task) (*model.Task, error) {
	if task == nil {
		return nil, util.NewInvalidInputError("Failed to create task: task cannot be nil")
	}
	if err := validateDriverTaskRequest(task); err != nil {
		return nil, err
	}
	request := *task
	// Only an authenticated explicit claim can initialize ownership. Reading a
	// task and sending it through the public API never transfers its authority.
	if !request.DriverClaim {
		request.DriverRetryGeneration, request.DriverRetryAttempt = nil, nil
	}
	request.DriverStoppedGeneration = nil
	if !request.DriverRecoveryUpdate {
		request.DriverCheckpoint, request.DriverCachedOutputs = nil, nil
	}
	if request.DriverWriteAuthority == nil {
		created, err := s.createTaskWithExecutor(s.db, &request, false)
		if err != nil {
			return nil, err
		}
		if created.DriverRetryGeneration != nil {
			return nil, staleDriverAttempt(created.UUID)
		}
		return clearDriverTaskAuthority(created), nil
	}
	if request.DriverClaim {
		if err := s.ensureDriverRetryPresence(request.RunUUID); err != nil {
			return nil, err
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to start transaction for driver task creation")
	}
	defer tx.Rollback()
	if err := s.lockRunForDriverTaskWrite(tx, request.RunUUID, request.DriverWriteAuthority.Generation); err != nil {
		return nil, err
	}
	if err := s.checkDriverTaskStop(tx, &request); err != nil {
		return nil, err
	}
	created, err := s.createTaskWithExecutor(tx, &request, true)
	if err != nil {
		return nil, err
	}
	created, err = s.getTaskForUpdate(tx, created.UUID)
	if err != nil {
		return nil, err
	}
	created, err = s.claimDriverTaskAttempt(tx, created, &request)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, util.NewInternalServerError(err, "Failed to commit driver task creation")
	}
	return clearDriverTaskAuthority(created), nil
}

// Share-lock the run before task rows. Independent tasks can write concurrently,
// while RetryRun and terminal finalization must acquire the exclusive run lock.
func (s *TaskStore) lockRunForDriverTaskWrite(tx *sql.Tx, runID string, generation int64) error {
	return s.lockRunForDriverTask(tx, runID, generation, false)
}

func (s *TaskStore) lockRunForDriverTask(tx *sql.Tx, runID string, generation int64, exclusive bool) error {
	if runID == "" {
		return util.NewInvalidInputError("Driver task writes require a run ID; include the task's run ID")
	}
	q := s.dbDialect.QuoteIdentifier
	query, args, err := s.dbDialect.QueryBuilder().
		Select(q("State"), q("Conditions"), q("RetryGeneration")).
		From(q("run_details")).
		Where(sq.Eq{q("UUID"): runID}).
		ToSql()
	if err != nil {
		return util.NewInternalServerError(err, "Failed to build run lock query for driver task write")
	}
	var state, conditions sql.NullString
	var currentGeneration int64
	if exclusive {
		query = s.dbDialect.SelectForUpdate(query)
	} else {
		query = s.dbDialect.SelectForShare(query)
	}
	if err := tx.QueryRow(query, args...).Scan(&state, &conditions, &currentGeneration); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return util.NewResourceNotFoundError("Run", runID)
		}
		return util.NewInternalServerError(err, "Failed to lock run %s for driver task write", runID)
	}
	if generation != currentGeneration {
		return util.NewFailedPreconditionError(
			fmt.Errorf("driver generation %d does not match run generation %d", generation, currentGeneration),
			"Run %s has a different retry generation; discard this stale driver attempt", runID)
	}
	if terminalRunStateValues[state.String] || (state.String == "" && terminalRunStateValues[conditions.String]) {
		return util.NewFailedPreconditionError(
			fmt.Errorf("run is already terminal"),
			"Run %s has finished; discard this driver attempt", runID)
	}
	return nil
}

func (s *TaskStore) createTaskWithExecutor(db taskWriteExecutor, task *model.Task, lockExisting bool) (*model.Task, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	logicalKey, err := taskLogicalKey(task)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to build logical task identity")
	}
	if logicalKey != nil {
		existingTask, err := s.findTaskByLogicalKeyWithExecutor(db, *logicalKey, false)
		if err != nil {
			return nil, err
		}
		if existingTask != nil {
			return existingTask, nil
		}
	}

	// Set up UUID for task.
	newTask := *task
	newTask.LogicalKey = logicalKey
	id, err := s.uuid.NewRandom()
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to create an task id")
	}
	newTask.UUID = id.String()

	if newTask.CreatedAtInSec == 0 {
		if newTask.StartedInSec == 0 {
			now := s.time.Now().Unix()
			newTask.StartedInSec = now
			newTask.CreatedAtInSec = now
		} else {
			newTask.CreatedAtInSec = newTask.StartedInSec
		}
	}

	// Auto-populate state history if state is set (mirrors Run behavior)
	// Only append if state_history is empty OR if last state differs from current state
	if newTask.State != 0 {
		if len(newTask.StateHistory) == 0 || getLastTaskState(newTask.StateHistory) != newTask.State {
			taskStatus := &apiv2.PipelineTask_TaskStatus{
				UpdateTime: &timestamppb.Timestamp{Seconds: s.time.Now().Unix()},
				State:      apiv2.PipelineTask_TaskState(newTask.State),
			}
			newEntry, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_TaskStatus{taskStatus})
			if err != nil {
				return nil, util.NewInternalServerError(err, "Failed to create state history entry")
			}
			if len(newEntry) > 0 {
				newTask.StateHistory = append(newTask.StateHistory, newEntry[0])
			}
		}
	}

	stateHistoryString := ""
	if history, err := json.Marshal(newTask.StateHistory); err == nil {
		stateHistoryString = string(history)
	} else {
		return nil, util.NewInternalServerError(err, "Failed to marshal state history in a new run")
	}

	podsString := ""
	if podNames, err := json.Marshal(newTask.Pods); err == nil {
		podsString = string(podNames)
	} else {
		return nil, util.NewInternalServerError(err, "Failed to marshal pod names in a new task")
	}

	inputParamsString := ""
	if inputParams, err := json.Marshal(newTask.InputParameters); err == nil {
		inputParamsString = string(inputParams)
	} else {
		return nil, util.NewInternalServerError(err, "Failed to marshal input parameters in a new task")
	}

	outputParamsString := ""
	if outputParams, err := json.Marshal(newTask.OutputParameters); err == nil {
		outputParamsString = string(outputParams)
	} else {
		return nil, util.NewInternalServerError(err, "Failed to marshal output parameters in a new task")
	}

	statusMetadataString := ""
	if statusMetadata, err := json.Marshal(newTask.StatusMetadata); err == nil {
		statusMetadataString = string(statusMetadata)
	} else {
		return nil, util.NewInternalServerError(err, "Failed to marshal status metadata in a new task")
	}

	typeAttrsString := ""
	if typeAttrs, err := json.Marshal(newTask.TypeAttrs); err == nil {
		typeAttrsString = string(typeAttrs)
	} else {
		return nil, util.NewInternalServerError(err, "Failed to marshal type attributes in a new task")
	}

	insert := qb.Insert(q(tableName))
	if logicalKey != nil {
		// Resolve the logical-identity race without aborting a PostgreSQL
		// transaction on a duplicate INSERT.
		insert = s.dbDialect.Upsert(tableName, []string{"LogicalKey"}, false, []string{"UUID"})
	}
	sql, args, err := insert.SetMap(
		sq.Eq{
			q("UUID"):                    newTask.UUID,
			q("Namespace"):               newTask.Namespace,
			q("RunUUID"):                 newTask.RunUUID,
			q("pods"):                    podsString,
			q("CreatedAtInSec"):          newTask.CreatedAtInSec,
			q("StartedInSec"):            newTask.StartedInSec,
			q("FinishedInSec"):           newTask.FinishedInSec,
			q("Fingerprint"):             newTask.Fingerprint,
			q("Name"):                    newTask.Name,
			q("DisplayName"):             newTask.DisplayName,
			q("ParentTaskUUID"):          newTask.ParentTaskUUID,
			q("ScopePath"):               newTask.ScopePath,
			q("State"):                   newTask.State,
			q("StatusMetadata"):          statusMetadataString,
			q("StateHistory"):            stateHistoryString,
			q("InputParameters"):         inputParamsString,
			q("OutputParameters"):        outputParamsString,
			q("Type"):                    newTask.Type,
			q("TypeAttrs"):               typeAttrsString,
			q("LogicalKey"):              newTask.LogicalKey,
			q("DriverRetryGeneration"):   newTask.DriverRetryGeneration,
			q("DriverRetryAttempt"):      newTask.DriverRetryAttempt,
			q("DriverStoppedGeneration"): nil,
			q("DriverCheckpoint"):        newTask.DriverCheckpoint,
			q("DriverCachedOutputs"):     newTask.DriverCachedOutputs,
			q("LifecycleMessage"):        nilOrLargeText(newTask.LifecycleMessage),
			q("LifecycleCategory"):       nilOrString(newTask.LifecycleCategory),
		},
	).
		ToSql()
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to create query to insert task to task table: %v",
			err.Error())
	}
	_, err = db.Exec(sql, args...)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to add task to task table: %v",
			err.Error())
	}
	if logicalKey != nil {
		// A locking read also observes a concurrently committed identity under
		// MySQL's REPEATABLE READ, even if the initial lookup saw no task.
		canonical, err := s.findTaskByLogicalKeyWithExecutor(db, *logicalKey, lockExisting)
		if err != nil {
			return nil, err
		}
		if canonical == nil {
			return nil, util.NewInternalServerError(fmt.Errorf("inserted logical task was not found"), "Failed to resolve logical task identity")
		}
		return canonical, nil
	}
	return &newTask, nil
}

// ListTasks Runs two SQL queries in a transaction to return a list of matching experiments, as well as their
// total_size. The total_size does not reflect the page size.
func (s *TaskStore) ListTasks(filterContext *model.FilterContext, opts *list.Options) ([]*model.Task, int, string, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	errorF := func(err error) ([]*model.Task, int, string, error) {
		return nil, 0, "", util.NewInternalServerError(err, "Failed to list tasks: %v", err)
	}

	// SQL for getting the filtered and paginated rows
	sqlBuilder := qb.Select(taskColumnsWithoutRecovery(q)...).From(q("tasks"))
	if filterContext.ReferenceKey != nil && filterContext.ReferenceKey.Type == model.RunResourceType {
		sqlBuilder = sqlBuilder.Where(sq.Eq{q("RunUUID"): filterContext.ID})
	}
	if filterContext.ReferenceKey != nil && filterContext.Type == model.TaskResourceType {
		sqlBuilder = sqlBuilder.Where(sq.Eq{q("ParentTaskUUID"): filterContext.ID})
	}
	if filterContext.ReferenceKey != nil && filterContext.Type == model.NamespaceResourceType {
		// Only add namespace filter if namespace is not empty
		// Empty namespace in single-user mode means list all tasks
		if filterContext.ID != "" {
			sqlBuilder = sqlBuilder.Where(sq.Eq{q("Namespace"): filterContext.ID})
		}
	}
	sqlBuilder = opts.AddFilterToSelect(sqlBuilder, q)

	rowsSQL, rowsArgs, err := opts.AddPaginationToSelect(sqlBuilder, q, s.dbDialect.StringCollation()).ToSql()
	if err != nil {
		return errorF(err)
	}

	// SQL for getting total size. This matches the query to get all the rows above, in order
	// to do the same filter, but counts instead of scanning the rows.
	sqlBuilder = qb.Select("count(*)").From(q("tasks"))
	if filterContext.ReferenceKey != nil && filterContext.ReferenceKey.Type == model.RunResourceType {
		sqlBuilder = sqlBuilder.Where(sq.Eq{q("RunUUID"): filterContext.ID})
	}
	if filterContext.ReferenceKey != nil && filterContext.Type == model.TaskResourceType {
		sqlBuilder = sqlBuilder.Where(sq.Eq{q("ParentTaskUUID"): filterContext.ID})
	}
	if filterContext.ReferenceKey != nil && filterContext.Type == model.NamespaceResourceType {
		// Only add namespace filter if namespace is not empty
		// Empty namespace in single-user mode means list all tasks
		if filterContext.ID != "" {
			sqlBuilder = sqlBuilder.Where(sq.Eq{q("Namespace"): filterContext.ID})
		}
	}
	sizeSQL, sizeArgs, err := opts.AddFilterToSelect(sqlBuilder, q).ToSql()
	if err != nil {
		return errorF(err)
	}

	// Use a transaction to make sure we're returning the total_size of the same rows queried
	tx, err := s.db.Begin()
	if err != nil {
		glog.Errorf("Failed to start transaction to list tasks")
		return errorF(err)
	}
	defer tx.Rollback()

	rows, err := tx.Query(rowsSQL, rowsArgs...)
	if err != nil {
		tx.Rollback()
		return errorF(err)
	}
	defer rows.Close()
	if err := rows.Err(); err != nil {
		tx.Rollback()
		return errorF(err)
	}
	exps, err := s.scanRows(rows)
	if err != nil {
		tx.Rollback()
		return errorF(err)
	}

	sizeRow, err := tx.Query(sizeSQL, sizeArgs...)
	if err != nil {
		tx.Rollback()
		return errorF(err)
	}
	defer sizeRow.Close()
	if err := sizeRow.Err(); err != nil {
		tx.Rollback()
		return errorF(err)
	}
	total_size, err := list.ScanRowToTotalSize(sizeRow)
	if err != nil {
		tx.Rollback()
		return errorF(err)
	}

	err = tx.Commit()
	if err != nil {
		glog.Errorf("Failed to commit transaction to list experiments")
		return errorF(err)
	}

	if len(exps) <= opts.PageSize {
		if err := hydrateArtifactsForTasks(s.db, exps, s.dbDialect); err != nil {
			return errorF(err)
		}
		return exps, total_size, "", nil
	}

	npt, err := opts.NextPageToken(exps[opts.PageSize])
	page := exps[:opts.PageSize]
	if err := hydrateArtifactsForTasks(s.db, page, s.dbDialect); err != nil {
		return errorF(err)
	}
	return page, total_size, npt, err
}

func (s *TaskStore) ListChildTasksByParentAndRun(parentTaskID, runID string, opts *list.Options) ([]*model.Task, int, string, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	errorF := func(err error) ([]*model.Task, int, string, error) {
		return nil, 0, "", util.NewInternalServerError(err, "Failed to list tasks: %v", err)
	}

	sqlBuilder := qb.Select(taskColumnsWithoutRecovery(q)...).From(q("tasks")).
		Where(sq.Eq{q("RunUUID"): runID}).
		Where(sq.Eq{q("ParentTaskUUID"): parentTaskID})
	sqlBuilder = opts.AddFilterToSelect(sqlBuilder, q)

	rowsSQL, rowsArgs, err := opts.AddPaginationToSelect(sqlBuilder, q, s.dbDialect.StringCollation()).ToSql()
	if err != nil {
		return errorF(err)
	}

	countBuilder := qb.Select("count(*)").From(q("tasks")).
		Where(sq.Eq{q("RunUUID"): runID}).
		Where(sq.Eq{q("ParentTaskUUID"): parentTaskID})
	sizeSQL, sizeArgs, err := opts.AddFilterToSelect(countBuilder, q).ToSql()
	if err != nil {
		return errorF(err)
	}

	tx, err := s.db.Begin()
	if err != nil {
		glog.Errorf("Failed to start transaction to list tasks by parent and run")
		return errorF(err)
	}
	defer tx.Rollback()

	rows, err := tx.Query(rowsSQL, rowsArgs...)
	if err != nil {
		tx.Rollback()
		return errorF(err)
	}
	defer rows.Close()
	if err := rows.Err(); err != nil {
		tx.Rollback()
		return errorF(err)
	}
	tasks, err := s.scanRows(rows)
	if err != nil {
		tx.Rollback()
		return errorF(err)
	}

	sizeRow, err := tx.Query(sizeSQL, sizeArgs...)
	if err != nil {
		tx.Rollback()
		return errorF(err)
	}
	defer sizeRow.Close()
	if err := sizeRow.Err(); err != nil {
		tx.Rollback()
		return errorF(err)
	}
	totalSize, err := list.ScanRowToTotalSize(sizeRow)
	if err != nil {
		tx.Rollback()
		return errorF(err)
	}

	err = tx.Commit()
	if err != nil {
		glog.Errorf("Failed to commit transaction to list tasks by parent and run")
		return errorF(err)
	}

	if len(tasks) <= opts.PageSize {
		if err := hydrateArtifactsForTasks(s.db, tasks, s.dbDialect); err != nil {
			return errorF(err)
		}
		return tasks, totalSize, "", nil
	}

	npt, err := opts.NextPageToken(tasks[opts.PageSize])
	page := tasks[:opts.PageSize]
	if err := hydrateArtifactsForTasks(s.db, page, s.dbDialect); err != nil {
		return errorF(err)
	}
	return page, totalSize, npt, err
}

func (s *TaskStore) GetTask(id string) (*model.Task, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	toSQL, args, err := qb.
		Select(dialect.QuoteAll(q, taskColumns)...).
		From(q("tasks")).
		Where(sq.Eq{q("tasks") + "." + q("UUID"): id}).
		Limit(1).ToSql()
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to create query to get task: %v", err.Error())
	}
	r, err := s.db.Query(toSQL, args...)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to get task: %v", err.Error())
	}
	defer r.Close()
	tasks, err := s.scanRows(r)

	if err != nil || len(tasks) > 1 {
		return nil, util.NewInternalServerError(err, "Failed to get pipeline: %v", err)
	}
	if len(tasks) == 0 {
		return nil, util.NewResourceNotFoundError("task", fmt.Sprint(id))
	}
	// Hydrate artifacts for this task
	if err := hydrateArtifactsForTasks(s.db, []*model.Task{tasks[0]}, s.dbDialect); err != nil {
		return nil, util.NewInternalServerError(err, "Failed to hydrate task artifacts")
	}
	return tasks[0], nil
}

func (s *TaskStore) FindLatestCachedTask(namespace, fingerprint string) (*model.Task, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	sqlBuilder := qb.
		Select(taskColumnsWithoutRecovery(q)...).
		From(q("tasks")).
		Where(sq.Expr("EXISTS (SELECT 1 FROM " + q("run_details") + " WHERE " +
			q("run_details") + "." + q("UUID") + " = " + q("tasks") + "." + q("RunUUID") + " AND (" +
			q("run_details") + "." + q("ImportedFrom") + " IS NULL OR " + q("run_details") + "." + q("ImportedFrom") + " = ''))")).
		Where(sq.Eq{
			q("Fingerprint"): fingerprint,
			q("State"):       model.TaskStatus(apiv2.PipelineTask_SUCCEEDED),
		})
	if namespace != "" {
		sqlBuilder = sqlBuilder.Where(sq.Eq{q("Namespace"): namespace})
	}

	sqlStr, args, err := sqlBuilder.
		OrderBy(q("CreatedAtInSec")+" DESC", q("UUID")+" DESC").
		Limit(1).
		ToSql()
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to create query to find latest cached task: %v", err.Error())
	}

	rows, err := s.db.Query(sqlStr, args...)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to find latest cached task: %v", err.Error())
	}
	defer rows.Close()

	tasks, err := s.scanRows(rows)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to scan latest cached task: %v", err.Error())
	}
	if len(tasks) == 0 {
		return nil, nil
	}
	if err := hydrateArtifactsForTasks(s.db, []*model.Task{tasks[0]}, s.dbDialect); err != nil {
		return nil, util.NewInternalServerError(err, "Failed to hydrate latest cached task artifacts")
	}
	return tasks[0], nil
}

// GetTasksByIDs fetches a batch of tasks keyed by task ID without hydrating artifacts.
// It joins the requested IDs to the stored UUIDs in SQL using the column's
// own comparison semantics, returning the matching request spelling alongside
// each row to preserve database collation and trailing whitespace behavior.
// Requests with more than maxIDsPerQuery distinct IDs are partitioned into bounded
// batches to stay within compound SELECT limits (such as SQLite's SQLITE_LIMIT_COMPOUND_SELECT).
func (s *TaskStore) GetTasksByIDs(taskIDs []string) (map[string]*model.Task, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	tasksByID := make(map[string]*model.Task)
	if len(taskIDs) == 0 {
		return tasksByID, nil
	}

	dedupedTaskIDs := make([]string, 0, len(taskIDs))
	seenTaskIDs := make(map[string]struct{}, len(taskIDs))
	for _, taskID := range taskIDs {
		if taskID == "" {
			continue
		}
		if _, seen := seenTaskIDs[taskID]; seen {
			continue
		}
		seenTaskIDs[taskID] = struct{}{}
		dedupedTaskIDs = append(dedupedTaskIDs, taskID)
	}
	if len(dedupedTaskIDs) == 0 {
		return tasksByID, nil
	}

	selectCols := append([]string{q("req") + "." + q("req_id")}, taskColumnsWithoutRecovery(q)...)

	for i := 0; i < len(dedupedTaskIDs); i += maxIDsPerQuery {
		end := i + maxIDsPerQuery
		if end > len(dedupedTaskIDs) {
			end = len(dedupedTaskIDs)
		}
		chunk := dedupedTaskIDs[i:end]

		args := make([]interface{}, len(chunk))
		for j, id := range chunk {
			args[j] = id
		}

		unionClause := "(SELECT ? AS " + q("req_id") + strings.Repeat(" UNION ALL SELECT ?", len(chunk)-1) + ") " + q("req")
		joinClause := unionClause + " ON " + q(tableName) + "." + q("UUID") + " = " + q("req") + "." + q("req_id")

		queryBuilder := qb.
			Select(selectCols...).
			From(q(tableName)).
			Join(joinClause, args...).
			OrderBy(q(tableName)+"."+q("RunUUID")+" ASC", q(tableName)+"."+q("CreatedAtInSec")+" ASC", q(tableName)+"."+q("UUID")+" ASC")

		var rowsSQL string
		var rowsArgs []interface{}
		var err error
		if s.dbDialect != nil {
			rowsSQL, rowsArgs, err = s.dbDialect.FinalizeSelect(queryBuilder)
		} else {
			rowsSQL, rowsArgs, err = queryBuilder.ToSql()
		}
		if err != nil {
			return nil, util.NewInternalServerError(err, "Failed to create query to get tasks by IDs: %v", err.Error())
		}

		rows, err := s.db.Query(rowsSQL, rowsArgs...)
		if err != nil {
			return nil, util.NewInternalServerError(err, "Failed to get tasks by IDs: %v", err.Error())
		}

		for rows.Next() {
			var reqID string
			scanner := &reqIDRowScanner{
				reqID: &reqID,
				inner: rows,
			}
			task, err := scanTaskRow(scanner)
			if err != nil {
				rows.Close()
				return nil, util.NewInternalServerError(err, "Failed to scan tasks by IDs: %v", err.Error())
			}
			tasksByID[reqID] = task
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, util.NewInternalServerError(err, "Failed to iterate tasks by IDs: %v", err.Error())
		}
		rows.Close()
	}

	return tasksByID, nil
}

// getTaskForUpdate retrieves a task with a row-level lock (SELECT ... FOR UPDATE).
// This must be called within a transaction.
// The lock ensures that no other transaction can modify this row until the current transaction completes.
// For MySQL/PostgreSQL, this adds FOR UPDATE. For SQLite (tests), it's a no-op since SQLite doesn't support row locks.
func (s *TaskStore) getTaskForUpdate(tx *sql.Tx, id string) (*model.Task, error) {
	return s.getTaskForUpdateWithRecovery(tx, id, true)
}

func (s *TaskStore) getTaskForUpdateWithRecovery(tx *sql.Tx, id string, recovery bool) (*model.Task, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	columns := taskColumnsWithoutRecovery(q)
	if recovery {
		columns = dialect.QuoteAll(q, taskColumns)
	}
	// Build SELECT query
	sqlStr, args, err := qb.
		Select(columns...).
		From(q("tasks")).
		Where(sq.Eq{q("tasks") + "." + q("UUID"): id}).
		Limit(1).
		ToSql()
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to create query to get task for update: %v", err.Error())
	}

	// Add FOR UPDATE clause using the dialect (MySQL adds it, SQLite doesn't)
	sqlStr = s.dbDialect.SelectForUpdate(sqlStr)

	// Execute query within the transaction
	row := tx.QueryRow(sqlStr, args...)

	task, err := scanTaskRow(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, util.NewResourceNotFoundError("task", fmt.Sprint(id))
		}
		return nil, util.NewInternalServerError(err, "Failed to get task for update: %v", err)
	}

	return task, nil
}

// errTaskAttemptMismatch is returned by updateTask when the stored task no longer matches the caller's guard.
var errTaskAttemptMismatch = errors.New("task is not the expected attempt")

// UpdateTask updates an existing task in the tasks table and returns the updated task.
// Uses row-level locking to prevent race conditions when multiple concurrent updates
// try to modify the same task (e.g., loop iterations propagating parameters to parent task).
func (s *TaskStore) UpdateTask(new *model.Task) (*model.Task, error) {
	return s.updateTask(new, nil)
}

// TaskAttemptGuard names the attempt of a task that a conditional update may touch.
type TaskAttemptGuard struct {
	// State is the state the stored task must still be in.
	State model.TaskStatus
	// ExecutorPod is the name of the executor pod that must still be the latest one recorded on
	// the stored task. A retry reset clears the pods, and a newer attempt records a different pod,
	// so a stale snapshot of an older attempt no longer matches.
	ExecutorPod string
}

// UpdateTaskIfAttempt updates a task like UpdateTask, but only while the stored task is in the
// guard's state and its latest executor pod is the guard's pod. It is for writers that infer an
// outcome from outside evidence and must not overwrite a report that arrived first, or a retry
// that started after the evidence was read. applied is false, with no error, when the guard fails.
func (s *TaskStore) UpdateTaskIfAttempt(guard TaskAttemptGuard, new *model.Task) (*model.Task, bool, error) {
	if guard.ExecutorPod == "" {
		return nil, false, util.NewInvalidInputError("Failed to update task: the guard needs an executor pod")
	}
	updated, err := s.updateTask(new, &guard)
	if errors.Is(err, errTaskAttemptMismatch) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return updated, true, nil
}

// latestExecutorPodName returns the name of the last executor pod recorded in pods, or "".
func latestExecutorPodName(pods model.JSONSlice) (string, error) {
	taskPods, err := model.JSONSliceToProtoSlice(pods, func() *apiv2.PipelineTask_TaskPod {
		return &apiv2.PipelineTask_TaskPod{}
	})
	if err != nil {
		return "", err
	}
	for i := len(taskPods) - 1; i >= 0; i-- {
		if taskPods[i].GetType() == apiv2.PipelineTask_EXECUTOR {
			return taskPods[i].GetName(), nil
		}
	}
	return "", nil
}

// updateTask implements UpdateTask. When guard is not nil the update is skipped, and
// errTaskAttemptMismatch returned, unless the locked task matches the guard.
func (s *TaskStore) updateTask(new *model.Task, guard *TaskAttemptGuard) (*model.Task, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	if new == nil {
		return nil, util.NewInvalidInputError("Failed to update task: task cannot be nil")
	}
	if new.UUID == "" {
		return nil, util.NewInvalidInputError("Failed to update task: task ID cannot be empty")
	}
	if err := validateDriverTaskRequest(new); err != nil {
		return nil, err
	}
	authority := new.DriverWriteAuthority
	tagged := authority != nil
	var sourceID string
	if authority != nil {
		sourceID = authority.SourceTaskID
	}

	// Start a transaction to ensure atomic read-merge-write with row locking
	tx, err := s.db.Begin()
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to start transaction for task update")
	}
	defer func() {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			glog.Warningf("Failed to rollback task update transaction for %s: %v", new.UUID, rbErr)
		}
	}()
	if tagged {
		if err := s.lockRunForDriverTaskWrite(tx, new.RunUUID, authority.Generation); err != nil {
			return nil, err
		}
	}

	// Get the current task state with a row-level lock (SELECT ... FOR UPDATE)
	// This prevents other concurrent updates from reading the same old state
	lockedOld, source, err := s.lockDriverTaskWriteRows(tx, new.UUID, sourceID)
	if err != nil {
		return nil, err
	}
	if tagged && lockedOld.RunUUID != new.RunUUID {
		return nil, util.NewInvalidInputError("Driver task run ID does not match the stored task; use the task's original run ID")
	}
	new, err = s.validateDriverTaskAttempt(new, lockedOld, source)
	if err != nil {
		return nil, err
	}
	if guard != nil {
		if lockedOld.State != guard.State {
			return nil, errTaskAttemptMismatch
		}
		latestPod, err := latestExecutorPodName(lockedOld.Pods)
		if err != nil {
			return nil, util.NewInternalServerError(err, "Failed to read pods of task %s", new.UUID)
		}
		if latestPod != guard.ExecutorPod {
			return nil, errTaskAttemptMismatch
		}
	}

	// Use the locked version for merging instead of the 'old' parameter
	// This ensures we merge against the most recent state

	// Build SET map dynamically so we only update provided fields.
	setMap := sq.Eq{}

	if new.DriverRecoveryUpdate {
		if new.DriverCheckpoint != nil {
			setMap[q("DriverCheckpoint")] = *new.DriverCheckpoint
		}
		if new.DriverCachedOutputs != nil {
			setMap[q("DriverCachedOutputs")] = *new.DriverCachedOutputs
		}
	}

	// Simple scalar/string fields: update if non-empty OR explicitly zero is meaningful.
	// For strings: only update when not empty to avoid erasing existing values unintentionally.
	if new.Namespace != "" {
		setMap[q("Namespace")] = new.Namespace
	}
	if new.RunUUID != "" {
		setMap[q("RunUUID")] = new.RunUUID
	}
	if new.Fingerprint != "" {
		setMap[q("Fingerprint")] = new.Fingerprint
	}
	if new.Name != "" {
		setMap[q("Name")] = new.Name
	}
	if new.DisplayName != "" {
		setMap[q("DisplayName")] = new.DisplayName
	}
	if new.ParentTaskUUID != nil {
		if *new.ParentTaskUUID == "" {
			setMap[q("ParentTaskUUID")] = nil
		} else {
			setMap[q("ParentTaskUUID")] = *new.ParentTaskUUID
		}
	}

	// State and Type default to 0 which are valid enums; update only when non-zero to avoid accidental resets.
	if new.State != 0 {
		setMap[q("State")] = new.State

		// Auto-populate state history when state changes (mirrors Run behavior)
		// Use lockedOld.StateHistory as the base to prevent race conditions
		mergedHistory := lockedOld.StateHistory

		// Check if we need to append new state to history
		if len(mergedHistory) == 0 || getLastTaskState(mergedHistory) != new.State {
			taskStatus := &apiv2.PipelineTask_TaskStatus{
				UpdateTime: &timestamppb.Timestamp{Seconds: s.time.Now().Unix()},
				State:      apiv2.PipelineTask_TaskState(new.State),
			}
			newEntry, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_TaskStatus{taskStatus})
			if err != nil {
				return nil, util.NewInternalServerError(err, "Failed to create state history entry")
			}
			if len(newEntry) > 0 {
				mergedHistory = append(mergedHistory, newEntry[0])
			}
		}

		// Marshal merged history
		if b, err := json.Marshal(mergedHistory); err == nil {
			setMap[q("StateHistory")] = string(b)
		} else {
			return nil, util.NewInternalServerError(err, "Failed to marshal state history in an updated task")
		}
	}

	if new.Type != 0 {
		setMap[q("Type")] = new.Type
	}
	// Timestamps: allow update when non-zero.
	if new.StartedInSec != 0 {
		setMap[q("StartedInSec")] = new.StartedInSec
	}
	// A recovered driver reopens its logical task without the failed attempt's end time.
	if new.FinishedInSec != 0 || (tagged && new.State == model.TaskStatus(apiv2.PipelineTask_RUNNING)) {
		setMap[q("FinishedInSec")] = new.FinishedInSec
	}

	// JSON/slice/map fields: update only if not nil (presence indicates intent).
	// Note: StateHistory is now auto-populated above when State changes
	if new.StatusMetadata != nil {
		if b, err := json.Marshal(new.StatusMetadata); err == nil {
			setMap[q("StatusMetadata")] = string(b)
		} else {
			return nil, util.NewInternalServerError(err, "Failed to marshal status metadata in an updated task")
		}
	}
	if new.Pods != nil {
		if b, err := json.Marshal(new.Pods); err == nil {
			setMap[q("pods")] = string(b)
		} else {
			return nil, util.NewInternalServerError(err, "Failed to marshal pod names in an updated task")
		}
	}

	// Merge input parameters using the locked old state
	// This prevents race conditions where concurrent updates might overwrite each other's parameters
	if new.InputParameters != nil {
		// Use lockedOld (from SELECT FOR UPDATE) instead of 'old' parameter
		oldInputParams := lockedOld.InputParameters
		merged, err := mergeParameters(oldInputParams, new.InputParameters)
		if err != nil {
			return nil, util.NewInternalServerError(err, "Failed to merge input parameters in an updated task")
		}
		if b, err := json.Marshal(merged); err == nil {
			setMap[q("InputParameters")] = string(b)
		} else {
			return nil, util.NewInternalServerError(err, "Failed to marshal input parameters in an updated task")
		}
	}

	// Merge output parameters using the locked old state
	// This prevents race conditions where concurrent updates might overwrite each other's parameters
	if new.OutputParameters != nil {
		// Use lockedOld (from SELECT FOR UPDATE) instead of 'old' parameter
		oldOutputParams := lockedOld.OutputParameters

		merged, err := mergeParameters(oldOutputParams, new.OutputParameters)
		if err != nil {
			return nil, util.NewInternalServerError(err, "Failed to merge output parameters in an updated task")
		}
		if b, err := json.Marshal(merged); err == nil {
			setMap[q("OutputParameters")] = string(b)
		} else {
			return nil, util.NewInternalServerError(err, "Failed to marshal output parameters in an updated task")
		}
	}

	if new.TypeAttrs != nil {
		if b, err := json.Marshal(new.TypeAttrs); err == nil {
			setMap[q("TypeAttrs")] = string(b)
		} else {
			return nil, util.NewInternalServerError(err, "Failed to marshal type attributes in an updated task")
		}
	}

	if new.LifecycleMessage != nil {
		if *new.LifecycleMessage == "" {
			setMap[q("LifecycleMessage")] = nil
		} else {
			setMap[q("LifecycleMessage")] = string(*new.LifecycleMessage)
		}
	}
	if new.LifecycleCategory != nil {
		if *new.LifecycleCategory == "" {
			setMap[q("LifecycleCategory")] = nil
		} else {
			setMap[q("LifecycleCategory")] = *new.LifecycleCategory
		}
	}

	if len(setMap) == 0 {
		// Nothing to update; commit transaction and return current record
		if err := tx.Commit(); err != nil {
			return nil, util.NewInternalServerError(err, "Failed to commit transaction (no changes)")
		}
		return s.GetTask(new.UUID)
	}

	// Build UPDATE query
	sqlStr, args, err := qb.
		Update(q(tableName)).
		SetMap(setMap).
		Where(sq.Eq{q("UUID"): new.UUID}).
		ToSql()
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to create query to update task: %v", err.Error())
	}

	// Execute UPDATE within the transaction
	// The row is already locked by our SELECT FOR UPDATE, so this is safe
	res, err := tx.Exec(sqlStr, args...)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to update task: %v", err.Error())
	}
	if rows, _ := res.RowsAffected(); rows == 0 {
		return nil, util.NewResourceNotFoundError("task", new.UUID)
	}

	// Commit the transaction to release the row lock and make changes visible
	if err := tx.Commit(); err != nil {
		return nil, util.NewInternalServerError(err, "Failed to commit transaction for task update")
	}

	glog.Infof("Successfully updated task %s with row-level locking", new.UUID)
	return s.GetTask(new.UUID)
}

func (s *TaskStore) ResetTasksForRetry(runID string, generation int64, taskIDs []string) error {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	if len(taskIDs) == 0 {
		return nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return util.NewInternalServerError(err, "Failed to start transaction for retry task reset")
	}
	defer func() {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			glog.Warningf("Failed to rollback retry task reset transaction: %v", rbErr)
		}
	}()

	if err := s.lockRunForDriverTaskWrite(tx, runID, generation); err != nil {
		return err
	}

	sqlStr, args, err := qb.
		Select(taskColumnsWithoutRecovery(q)...).
		From(q(tableName)).
		Where(sq.Eq{q("UUID"): taskIDs, q("RunUUID"): runID}).
		OrderBy(q("UUID") + " ASC").
		ToSql()
	if err != nil {
		return util.NewInternalServerError(err, "Failed to create query to read retry tasks: %v", err.Error())
	}
	sqlStr = s.dbDialect.SelectForUpdate(sqlStr)
	rows, err := tx.Query(sqlStr, args...)
	if err != nil {
		return util.NewInternalServerError(err, "Failed to load retry tasks for reset: %v", err.Error())
	}
	defer rows.Close()

	tasks := make([]*model.Task, 0, len(taskIDs))
	for rows.Next() {
		task, err := scanTaskRow(rows)
		if err != nil {
			return util.NewInternalServerError(err, "Failed to scan retry task for reset: %v", err.Error())
		}
		tasks = append(tasks, task)
	}
	if err := rows.Err(); err != nil {
		return util.NewInternalServerError(err, "Failed while reading retry tasks for reset: %v", err.Error())
	}

	retryStartedAt := s.time.Now().Unix()
	emptyJSONArray := "[]"
	for _, task := range tasks {
		mergedHistory := task.StateHistory
		if len(mergedHistory) == 0 || getLastTaskState(mergedHistory) != model.TaskStatus(apiv2.PipelineTask_RUNNING) {
			taskStatus := &apiv2.PipelineTask_TaskStatus{
				UpdateTime: &timestamppb.Timestamp{Seconds: retryStartedAt},
				State:      apiv2.PipelineTask_RUNNING,
			}
			newEntry, err := model.ProtoSliceToJSONSlice([]*apiv2.PipelineTask_TaskStatus{taskStatus})
			if err != nil {
				return util.NewInternalServerError(err, "Failed to build retry state history entry")
			}
			if len(newEntry) > 0 {
				mergedHistory = append(mergedHistory, newEntry[0])
			}
		}
		historyBytes, err := json.Marshal(mergedHistory)
		if err != nil {
			return util.NewInternalServerError(err, "Failed to marshal retry task state history")
		}

		var retryGeneration *int64
		if task.DriverRetryGeneration != nil {
			retryGeneration = &generation
		}
		updateSQL, updateArgs, err := qb.
			Update(q(tableName)).
			SetMap(sq.Eq{
				q("State"):                   model.TaskStatus(apiv2.PipelineTask_RUNNING),
				q("StartedInSec"):            retryStartedAt,
				q("FinishedInSec"):           0,
				q("StatusMetadata"):          nil,
				q("DriverRetryGeneration"):   retryGeneration,
				q("DriverRetryAttempt"):      nil,
				q("DriverStoppedGeneration"): nil,
				q("DriverCheckpoint"):        nil,
				q("DriverCachedOutputs"):     nil,
				q("LifecycleMessage"):        nil,
				q("LifecycleCategory"):       nil,
				q("pods"):                    emptyJSONArray,
				q("OutputParameters"):        emptyJSONArray,
				q("StateHistory"):            string(historyBytes),
			}).
			Where(sq.Eq{q("UUID"): task.UUID}).
			ToSql()
		if err != nil {
			return util.NewInternalServerError(err, "Failed to create query to reset retry task %s: %v", task.UUID, err.Error())
		}
		if _, err := tx.Exec(updateSQL, updateArgs...); err != nil {
			return util.NewInternalServerError(err, "Failed to reset retry task %s: %v", task.UUID, err.Error())
		}
	}

	if err := tx.Commit(); err != nil {
		return util.NewInternalServerError(err, "Failed to commit retry task reset transaction")
	}
	return nil
}

// mergeParameters merges new parameter updates into the stored parameter set.
// For normal updates, the later entry wins for the same logical key. Iterator-
// propagated values are a special case: some updates intentionally do not carry
// an iteration identifier, so the value hash remains part of the key to avoid
// collapsing distinct propagated values into one entry.
func mergeParameters(old, new model.JSONSlice) (model.JSONSlice, error) {
	typeFunc := func() *apiv2.PipelineTask_InputOutputs_IOParameter {
		return &apiv2.PipelineTask_InputOutputs_IOParameter{}
	}
	oldParams, err := model.JSONSliceToProtoSlice(old, typeFunc)
	if err != nil {
		return nil, err
	}
	newParams, err := model.JSONSliceToProtoSlice(new, typeFunc)
	if err != nil {
		return nil, err
	}
	makeKey := func(p *apiv2.PipelineTask_InputOutputs_IOParameter) (string, error) {
		key := fmt.Sprintf("%v-%s", p.Type, p.ParameterKey)
		if p.Producer != nil {
			key = fmt.Sprintf("%s-%s", key, p.Producer.TaskName)
			if p.Producer.Iteration != nil {
				key = fmt.Sprintf("%s-%d", key, *p.Producer.Iteration)
			}
		}
		// Include the value hash only for collected/iterator cases that lack
		// iteration identity. Ordinary parameters use type+key+producer(+iteration)
		// so a later update with a different value replaces the earlier entry.
		if parameterMergeKeyNeedsValueHash(p) {
			valueHash, err := hashProtoValue(p.GetValue())
			if err != nil {
				return "", err
			}
			key = fmt.Sprintf("%s-%s", key, valueHash)
		}
		return key, nil
	}
	mergedParams := map[string]*apiv2.PipelineTask_InputOutputs_IOParameter{}
	for _, p := range oldParams {
		key, err := makeKey(p)
		if err != nil {
			return nil, err
		}
		mergedParams[key] = p
	}
	for _, p := range newParams {
		key, err := makeKey(p)
		if err != nil {
			return nil, err
		}
		mergedParams[key] = p
	}
	paramsSlice := make([]*apiv2.PipelineTask_InputOutputs_IOParameter, 0, len(mergedParams))
	for _, p := range mergedParams {
		paramsSlice = append(paramsSlice, p)
	}
	parameters, err := model.ProtoSliceToJSONSlice(paramsSlice)
	if err != nil {
		return nil, err
	}
	return parameters, nil
}

// parameterMergeKeyNeedsValueHash reports whether a parameter's merge identity
// must include the value hash. Collected/iterator payloads sometimes propagate
// without an iteration index; hashing the value keeps those entries distinct.
// Ordinary parameters intentionally omit the value so later updates replace earlier ones.
func parameterMergeKeyNeedsValueHash(p *apiv2.PipelineTask_InputOutputs_IOParameter) bool {
	if p == nil {
		return false
	}
	switch p.Type {
	case apiv2.IOType_COLLECTED_INPUTS,
		apiv2.IOType_ITERATOR_INPUT,
		apiv2.IOType_ITERATOR_INPUT_RAW,
		apiv2.IOType_ITERATOR_OUTPUT:
		return p.Producer == nil || p.Producer.Iteration == nil
	default:
		return false
	}
}

func (s *TaskStore) GetChildTasks(taskID string) ([]*model.Task, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	toSQL, args, err := qb.
		Select(taskColumnsWithoutRecovery(q)...).
		From(q("tasks")).
		Where(sq.Eq{q("ParentTaskUUID"): taskID}).
		OrderBy(q("CreatedAtInSec")+" ASC", q("UUID")+" ASC").
		ToSql()

	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to create query to get child tasks: %v", err.Error())
	}

	rows, err := s.db.Query(toSQL, args...)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to get child tasks: %v", err.Error())
	}
	defer rows.Close()

	return s.scanRows(rows)
}

func (s *TaskStore) GetChildTasksByParentIDs(parentTaskIDs []string) (map[string][]*model.Task, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	childTasksByParent := make(map[string][]*model.Task)
	if len(parentTaskIDs) == 0 {
		return childTasksByParent, nil
	}

	dedupedParentTaskIDs := make([]string, 0, len(parentTaskIDs))
	seenParentTaskIDs := make(map[string]struct{}, len(parentTaskIDs))
	for _, parentTaskID := range parentTaskIDs {
		if parentTaskID == "" {
			continue
		}
		if _, seen := seenParentTaskIDs[parentTaskID]; seen {
			continue
		}
		seenParentTaskIDs[parentTaskID] = struct{}{}
		dedupedParentTaskIDs = append(dedupedParentTaskIDs, parentTaskID)
	}
	if len(dedupedParentTaskIDs) == 0 {
		return childTasksByParent, nil
	}

	rowsSQL, rowsArgs, err := qb.
		Select(q("UUID"), q("RunUUID"), q("Name"), q("ParentTaskUUID")).
		From(q("tasks")).
		Where(sq.Eq{q("ParentTaskUUID"): dedupedParentTaskIDs}).
		OrderBy(q("ParentTaskUUID")+" ASC", q("CreatedAtInSec")+" ASC", q("UUID")+" ASC").
		ToSql()
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to create query to get child task summaries: %v", err.Error())
	}

	rows, err := s.db.Query(rowsSQL, rowsArgs...)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to get child task summaries: %v", err.Error())
	}
	defer rows.Close()

	for rows.Next() {
		var uuid, runUUID, name string
		var parentTaskID sql.NullString
		if err := rows.Scan(&uuid, &runUUID, &name, &parentTaskID); err != nil {
			return nil, util.NewInternalServerError(err, "Failed to scan child task summary: %v", err.Error())
		}
		if !parentTaskID.Valid {
			continue
		}
		childTasksByParent[parentTaskID.String] = append(childTasksByParent[parentTaskID.String], &model.Task{
			UUID:    uuid,
			RunUUID: runUUID,
			Name:    name,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, util.NewInternalServerError(err, "Failed to iterate child task summaries: %v", err.Error())
	}
	return childTasksByParent, nil
}

// GetTaskCountForRun returns the total count of tasks for a given run ID.
// This is a lightweight operation that doesn't perform task hydration.
func (s *TaskStore) GetTaskCountForRun(runID string) (int, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	sizeSQL, sizeArgs, err := qb.
		Select("count(*)").
		From(q("tasks")).
		Where(sq.Eq{q("RunUUID"): runID}).
		ToSql()

	if err != nil {
		return 0, util.NewInternalServerError(err, "Failed to create task count query: %v", err.Error())
	}

	sizeRow, err := s.db.Query(sizeSQL, sizeArgs...)
	if err != nil {
		return 0, util.NewInternalServerError(err, "Failed to get task count: %v", err.Error())
	}
	defer sizeRow.Close()

	var total int
	sizeRow.Next()
	if err := sizeRow.Scan(&total); err != nil {
		return 0, util.NewInternalServerError(err, "Failed to scan task count: %v", err.Error())
	}

	return total, nil
}

// GetTaskCountsForRuns returns task counts keyed by run ID for the provided run IDs.
func (s *TaskStore) GetTaskCountsForRuns(runIDs []string) (map[string]int, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	countsByRunID := make(map[string]int)
	if len(runIDs) == 0 {
		return countsByRunID, nil
	}

	dedupedRunIDs := make([]string, 0, len(runIDs))
	seenRunIDs := make(map[string]struct{}, len(runIDs))
	for _, runID := range runIDs {
		if runID == "" {
			continue
		}
		if _, seen := seenRunIDs[runID]; seen {
			continue
		}
		seenRunIDs[runID] = struct{}{}
		dedupedRunIDs = append(dedupedRunIDs, runID)
		countsByRunID[runID] = 0
	}
	if len(dedupedRunIDs) == 0 {
		return countsByRunID, nil
	}

	rowsSQL, rowsArgs, err := qb.
		Select(q("RunUUID"), "count(*)").
		From(q("tasks")).
		Where(sq.Eq{q("RunUUID"): dedupedRunIDs}).
		GroupBy(q("RunUUID")).
		ToSql()
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to create grouped task count query: %v", err.Error())
	}

	rows, err := s.db.Query(rowsSQL, rowsArgs...)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to get grouped task counts: %v", err.Error())
	}
	defer rows.Close()

	for rows.Next() {
		var runID string
		var count int
		if err := rows.Scan(&runID, &count); err != nil {
			return nil, util.NewInternalServerError(err, "Failed to scan grouped task count: %v", err.Error())
		}
		countsByRunID[runID] = count
	}
	if err := rows.Err(); err != nil {
		return nil, util.NewInternalServerError(err, "Failed to iterate grouped task counts: %v", err.Error())
	}
	return countsByRunID, nil
}

func hashProtoValue(v *structpb.Value) (string, error) {
	// Deterministic binary marshal
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// getLastTaskState retrieves the state from the last entry in task state history.
// Returns 0 (unspecified) if history is empty or cannot be parsed.
func getLastTaskState(history model.JSONSlice) model.TaskStatus {
	if len(history) == 0 {
		return 0
	}

	// Convert JSONSlice to TaskStatus protobuf slice
	typeFunc := func() *apiv2.PipelineTask_TaskStatus {
		return &apiv2.PipelineTask_TaskStatus{}
	}

	histProtos, err := model.JSONSliceToProtoSlice(history, typeFunc)
	if err != nil || len(histProtos) == 0 {
		glog.Warningf("Failed to parse state history: %v", err)
		return 0
	}

	lastEntry := histProtos[len(histProtos)-1]
	return model.TaskStatus(lastEntry.GetState())
}

// DeleteTasksForRun deletes all tasks associated with a specific run.
// This should be called before deleting a run to avoid foreign key constraint violations.
func (s *TaskStore) DeleteTasksForRun(tx *sql.Tx, runUUID string) error {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	deleteSQL, deleteArgs, err := qb.Delete(q(tableName)).Where(sq.Eq{q("RunUUID"): runUUID}).ToSql()
	if err != nil {
		return util.NewInternalServerError(err, "Failed to create query to delete tasks for run: %s", runUUID)
	}

	var result sql.Result
	if tx != nil {
		result, err = tx.Exec(deleteSQL, deleteArgs...)
	} else {
		result, err = s.db.Exec(deleteSQL, deleteArgs...)
	}

	if err != nil {
		return util.NewInternalServerError(err, "Failed to delete tasks for run %s from table", runUUID)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		glog.V(4).Infof("Deleted tasks for run %s (rows affected unknown)", runUUID)
	} else {
		glog.V(4).Infof("Deleted %d tasks for run %s", rowsAffected, runUUID)
	}

	return nil
}
