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
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/golang/glog"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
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
	"LifecycleMessage",
	"LifecycleCategory",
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
	// UpdateTaskWithRetryFence updates an existing task entry in the database with retry fencing.
	UpdateTaskWithRetryFence(new *model.Task, expectedRetryGeneration int64) (*model.Task, error)
	// UpdateTaskWithRetryFenceIfState is UpdateTaskWithRetryFence that applies only while the
	// stored task is still in expectedState.
	UpdateTaskWithRetryFenceIfState(new *model.Task, expectedRetryGeneration int64, expectedState model.TaskStatus) (updated *model.Task, applied bool, err error)

	// GetRetryTaskIDs selects attempts that have not completed successfully.
	GetRetryTaskIDs(ctx context.Context, runUUID string) ([]string, error)

	// ResetTasksForRetry clears attempt-local state so retried tasks can resume
	// from a clean RUNNING attempt while preserving task history.
	ResetTasksForRetry(runUUID string, retryGeneration int64, taskIDs []string) error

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
	dbDialect               dialect.DBDialect
	db                      *sql.DB
	time                    util.TimeInterface
	uuid                    util.UUIDGeneratorInterface
	withoutCachedTaskColumn atomic.Bool
}

// NewTaskStore creates a new TaskStore.
func NewTaskStore(db *sql.DB, clock util.TimeInterface, uuid util.UUIDGeneratorInterface, d dialect.DBDialect) *TaskStore {
	store := &TaskStore{
		dbDialect: d,
		db:        db,
		time:      clock,
		uuid:      uuid,
	}
	if db != nil {
		// Use the compatible schema until the column is confirmed present.
		store.withoutCachedTaskColumn.Store(true)
		if _, err := store.refreshCachedTaskColumn(db); err != nil {
			glog.Warningf("Could not inspect cached task column: %v", err)
		}
	}
	return store
}

// refreshCachedTaskColumn adopts the column once it is added. Updates and
// resets refresh through the transaction that already locked the task rows.
func (s *TaskStore) refreshCachedTaskColumn(query interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (bool, error) {
	if !s.withoutCachedTaskColumn.Load() {
		return true, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var present bool
	if err := query.QueryRowContext(ctx, dialect.CachedTaskColumnQuery(s.dbDialect.Name())).Scan(&present); err != nil {
		return false, err
	}
	if present {
		s.withoutCachedTaskColumn.Store(false)
	}
	return present, nil
}

// taskProjection adds cache provenance to the shared task columns for task reads.
func (s *TaskStore) taskProjection(table string) []string {
	q := s.dbDialect.QuoteIdentifier
	prefix := ""
	if table != "" {
		prefix = q(table) + "."
	}
	columns := make([]string, 0, len(taskColumns)+1)
	for _, column := range taskColumns {
		columns = append(columns, prefix+q(column))
	}
	if s.withoutCachedTaskColumn.Load() {
		return append(columns, "NULL AS "+q("CachedTaskUUID"))
	}
	return append(columns, prefix+q("CachedTaskUUID"))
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

type taskRowScanner interface{ Scan(dest ...any) error }

// scanTaskRow reads the shared task columns used by run hydration.
func scanTaskRow(row taskRowScanner) (*model.Task, error) {
	return scanTask(row, false)
}

// scanTaskRowWithProvenance reads the projection returned by TaskStore.taskProjection.
func scanTaskRowWithProvenance(row taskRowScanner) (*model.Task, error) {
	return scanTask(row, true)
}

func scanTask(row taskRowScanner, includeProvenance bool) (*model.Task, error) {
	result, err := scanTaskRowWithSortFields(row, includeProvenance)
	if err != nil {
		return nil, err
	}
	return result.Task, nil
}

// taskListRow preserves nullable scalar sort values without changing API models.
type taskListRow struct {
	*model.Task
	sortFields map[string]interface{}
}

func (t *taskListRow) GetFieldValue(name string) interface{} {
	if value, ok := t.sortFields[name]; ok {
		return value
	}
	return t.Task.GetFieldValue(name)
}

func scanTaskRowWithSortFields(row taskRowScanner, includeProvenance bool) (*taskListRow, error) {
	var uuid, namespace, runUUID, fingerprint string
	var name, displayName, parentTaskID, pods, statusMetadata, stateHistory, inputParams, outputParams, typeAttrs, scopePath, logicalKey sql.NullString
	var createdAtInSec, startedInSec, finishedInSec sql.NullInt64
	var taskState, taskType int32
	var lifecycleMessage, lifecycleCategory, cachedTaskUUID sql.NullString
	dest := []any{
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
		&lifecycleMessage,
		&lifecycleCategory,
	}
	if includeProvenance {
		dest = append(dest, &cachedTaskUUID)
	}
	if err := row.Scan(dest...); err != nil {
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
	var cachedTaskID *string
	if cachedTaskUUID.Valid {
		cachedTaskID = &cachedTaskUUID.String
	}
	task := &model.Task{
		CachedTaskUUID:    cachedTaskID,
		UUID:              uuid,
		Namespace:         namespace,
		RunUUID:           runUUID,
		Pods:              podsNew,
		CreatedAtInSec:    createdAtInSec.Int64,
		StartedInSec:      startedInSec.Int64,
		FinishedInSec:     finishedInSec.Int64,
		Fingerprint:       fingerprint,
		Name:              name.String,
		DisplayName:       displayName.String,
		ParentTaskUUID:    parentTaskIDNew,
		State:             model.TaskStatus(taskState),
		StatusMetadata:    statusMetadataNew,
		StateHistory:      stateHistoryNew,
		InputParameters:   inputParameters,
		OutputParameters:  outputParameters,
		Type:              model.TaskType(taskType),
		TypeAttrs:         typeAttrsData,
		ScopePath:         scopePathStr,
		LogicalKey:        logicalKeyNew,
		LifecycleMessage:  lifecycleMessagePtr,
		LifecycleCategory: lifecycleCategoryPtr,
	}
	return &taskListRow{Task: task, sortFields: map[string]interface{}{
		"Name": NullStringToPointer(name), "DisplayName": NullStringToPointer(displayName),
		"StartedInSec": NullInt64ToPointer(startedInSec), "FinishedInSec": NullInt64ToPointer(finishedInSec),
		"ScopePath": NullStringToPointer(scopePath), "LifecycleMessage": lifecycleMessagePtr, "LifecycleCategory": lifecycleCategoryPtr,
	}}, nil
}

type taskQueryer interface {
	Query(string, ...any) (*sql.Rows, error)
}

// hydrateArtifactsForTasks replaces transient artifact slices in one batch.
func hydrateArtifactsForTasks(db taskQueryer, tasks []*model.Task, d dialect.DBDialect) error {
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
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	return nil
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
	tasks, _, err := s.scanRowsWithSortFields(rows)
	return tasks, err
}

func (s *TaskStore) scanRowsWithSortFields(rows *sql.Rows) ([]*model.Task, []*taskListRow, error) {
	var tasks []*model.Task
	var cursors []*taskListRow
	for rows.Next() {
		row, err := scanTaskRowWithSortFields(rows, true)
		if err != nil {
			return nil, nil, err
		}
		tasks = append(tasks, row.Task)
		cursors = append(cursors, row)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return tasks, cursors, nil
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

func (s *TaskStore) findTaskByLogicalKey(logicalKey string) (*model.Task, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	rowSQL, rowArgs, err := qb.
		Select(s.taskProjection("")...).
		From(q(tableName)).
		Where(sq.Eq{q("LogicalKey"): logicalKey}).
		ToSql()
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to create logical task key query: %v", err.Error())
	}
	task, err := scanTaskRowWithProvenance(s.db.QueryRow(rowSQL, rowArgs...))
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
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	existingTask, err := s.FindTaskByLogicalIdentity(task)
	if err != nil {
		return nil, err
	}
	if existingTask != nil {
		return existingTask, nil
	}

	// Set up UUID for task.
	newTask := *task
	newTask.LogicalKey, err = taskLogicalKey(task)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to build logical task identity")
	}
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

	hasCachedTaskColumn, err := s.refreshCachedTaskColumn(s.db)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to inspect cache provenance schema")
	}
	if !hasCachedTaskColumn {
		newTask.CachedTaskUUID = nil
	} else if newTask.CachedTaskUUID != nil {
		if err := s.validateCacheProducer(s.db, newTask.RunUUID, newTask.State, newTask.Fingerprint, *newTask.CachedTaskUUID); err != nil {
			return nil, err
		}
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

	values := sq.Eq{
		q("UUID"):              newTask.UUID,
		q("Namespace"):         newTask.Namespace,
		q("RunUUID"):           newTask.RunUUID,
		q("pods"):              podsString,
		q("CreatedAtInSec"):    newTask.CreatedAtInSec,
		q("StartedInSec"):      newTask.StartedInSec,
		q("FinishedInSec"):     newTask.FinishedInSec,
		q("Fingerprint"):       newTask.Fingerprint,
		q("Name"):              newTask.Name,
		q("DisplayName"):       newTask.DisplayName,
		q("ParentTaskUUID"):    newTask.ParentTaskUUID,
		q("ScopePath"):         newTask.ScopePath,
		q("State"):             newTask.State,
		q("StatusMetadata"):    statusMetadataString,
		q("StateHistory"):      stateHistoryString,
		q("InputParameters"):   inputParamsString,
		q("OutputParameters"):  outputParamsString,
		q("Type"):              newTask.Type,
		q("TypeAttrs"):         typeAttrsString,
		q("LogicalKey"):        newTask.LogicalKey,
		q("LifecycleMessage"):  nilOrLargeText(newTask.LifecycleMessage),
		q("LifecycleCategory"): nilOrString(newTask.LifecycleCategory),
	}
	if hasCachedTaskColumn {
		values[q("CachedTaskUUID")] = newTask.CachedTaskUUID
	}
	sql, args, err := qb.Insert(q(tableName)).SetMap(values).ToSql()
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to create query to insert task to task table: %v",
			err.Error())
	}
	_, err = s.db.Exec(sql, args...)
	if err != nil {
		if newTask.LogicalKey != nil {
			existingTask, findErr := s.findTaskByLogicalKey(*newTask.LogicalKey)
			if findErr == nil && existingTask != nil {
				return existingTask, nil
			}
		}
		return nil, util.NewInternalServerError(err, "Failed to add task to task table: %v",
			err.Error())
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
	sqlBuilder := qb.Select(s.taskProjection("")...).From(q("tasks"))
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
	tx, err := beginTaskReadSnapshot(s.db)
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
	exps, cursors, err := s.scanRowsWithSortFields(rows)
	if err != nil {
		tx.Rollback()
		return errorF(err)
	}

	var totalSize int
	if err := tx.QueryRow(sizeSQL, sizeArgs...).Scan(&totalSize); err != nil {
		return errorF(err)
	}

	var next string
	if len(exps) > opts.PageSize {
		next, err = opts.NextPageToken(cursors[opts.PageSize])
		if err != nil {
			return errorF(err)
		}
		exps = exps[:opts.PageSize]
	}
	if err := hydrateArtifactsForTasks(tx, exps, s.dbDialect); err != nil {
		return errorF(err)
	}
	if err := tx.Commit(); err != nil {
		return errorF(err)
	}
	return exps, totalSize, next, nil
}

func (s *TaskStore) ListChildTasksByParentAndRun(parentTaskID, runID string, opts *list.Options) ([]*model.Task, int, string, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	errorF := func(err error) ([]*model.Task, int, string, error) {
		return nil, 0, "", util.NewInternalServerError(err, "Failed to list tasks: %v", err)
	}

	sqlBuilder := qb.Select(s.taskProjection("")...).From(q("tasks")).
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

	tx, err := beginTaskReadSnapshot(s.db)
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
	tasks, cursors, err := s.scanRowsWithSortFields(rows)
	if err != nil {
		tx.Rollback()
		return errorF(err)
	}

	var totalSize int
	if err := tx.QueryRow(sizeSQL, sizeArgs...).Scan(&totalSize); err != nil {
		return errorF(err)
	}

	var next string
	if len(tasks) > opts.PageSize {
		next, err = opts.NextPageToken(cursors[opts.PageSize])
		if err != nil {
			return errorF(err)
		}
		tasks = tasks[:opts.PageSize]
	}
	if err := hydrateArtifactsForTasks(tx, tasks, s.dbDialect); err != nil {
		return errorF(err)
	}
	if err := tx.Commit(); err != nil {
		return errorF(err)
	}
	return tasks, totalSize, next, nil
}

// A retry moves current log references to history atomically. Keep every
// task projection and its current artifact hydration on the same snapshot.
func beginTaskReadSnapshot(db *sql.DB) (*sql.Tx, error) {
	return db.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
}

func (s *TaskStore) GetTask(id string) (*model.Task, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	toSQL, args, err := qb.
		Select(s.taskProjection("")...).
		From(q("tasks")).
		Where(sq.Eq{q("tasks") + "." + q("UUID"): id}).
		Limit(1).ToSql()
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to create query to get task: %v", err.Error())
	}
	tx, err := beginTaskReadSnapshot(s.db)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to start task read")
	}
	defer tx.Rollback()
	r, err := tx.Query(toSQL, args...)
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
	if err := hydrateArtifactsForTasks(tx, []*model.Task{tasks[0]}, s.dbDialect); err != nil {
		return nil, util.NewInternalServerError(err, "Failed to hydrate task artifacts")
	}
	if err := tx.Commit(); err != nil {
		return nil, util.NewInternalServerError(err, "Failed to finish task read")
	}
	return tasks[0], nil
}

func (s *TaskStore) eligibleCacheProducers(fingerprint string, columns ...string) sq.SelectBuilder {
	q := s.dbDialect.QuoteIdentifier
	return s.dbDialect.QueryBuilder().
		Select(columns...).
		From(q("tasks")).
		Where(sq.Expr("EXISTS (SELECT 1 FROM " + q("run_details") + " WHERE " +
			q("run_details") + "." + q("UUID") + " = " + q("tasks") + "." + q("RunUUID") + " AND (" +
			q("run_details") + "." + q("ImportedFrom") + " IS NULL OR " + q("run_details") + "." + q("ImportedFrom") + " = ''))")).
		Where(sq.Eq{
			q("Fingerprint"): fingerprint,
			q("State"):       model.TaskStatus(apiv2.PipelineTask_SUCCEEDED),
		})
}

func (s *TaskStore) FindLatestCachedTask(namespace, fingerprint string) (*model.Task, error) {
	q := s.dbDialect.QuoteIdentifier
	sqlBuilder := s.eligibleCacheProducers(fingerprint, s.taskProjection("")...)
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

	tx, err := beginTaskReadSnapshot(s.db)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to start task read")
	}
	defer tx.Rollback()
	rows, err := tx.Query(sqlStr, args...)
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
	if err := hydrateArtifactsForTasks(tx, []*model.Task{tasks[0]}, s.dbDialect); err != nil {
		return nil, util.NewInternalServerError(err, "Failed to hydrate latest cached task artifacts")
	}
	if err := tx.Commit(); err != nil {
		return nil, util.NewInternalServerError(err, "Failed to finish task read")
	}
	return tasks[0], nil
}

type cacheProvenanceQueryer interface {
	QueryRow(query string, args ...any) *sql.Row
}

// Read the same persisted run and experiment ownership used by authorization,
// including legacy references, on the same connection as the task update.
func (s *TaskStore) cacheRunNamespace(db cacheProvenanceQueryer, runID string) (string, error) {
	q := s.dbDialect.QuoteIdentifier
	run := dialect.QualifiedColumn(q, "r")
	experiment := dialect.QualifiedColumn(q, "e")
	ref := dialect.QualifiedColumn(q, "rr")
	legacyReference := func(id string, ownerType, referenceType model.ResourceType) string {
		return fmt.Sprintf("(SELECT NULLIF(%s, '') FROM %s AS rr WHERE %s = %s AND %s = '%s' AND %s = '%s')",
			ref("ReferenceUUID"), q("resource_references"), ref("ResourceUUID"), id,
			ref("ResourceType"), ownerType, ref("ReferenceType"), referenceType)
	}
	runNamespace := fmt.Sprintf("COALESCE(NULLIF(%s, ''), %s)", run("Namespace"),
		legacyReference(run("UUID"), model.RunResourceType, model.NamespaceResourceType))
	experimentID := fmt.Sprintf("COALESCE(NULLIF(%s, ''), %s)", run("ExperimentUUID"),
		legacyReference(run("UUID"), model.RunResourceType, model.ExperimentResourceType))
	namespace := fmt.Sprintf("COALESCE(NULLIF(%s, '%s'), NULLIF(%s, ''), %s, '')",
		runNamespace, model.NoNamespace, experiment("Namespace"),
		legacyReference(experiment("UUID"), model.ExperimentResourceType, model.NamespaceResourceType))
	query, args, err := s.dbDialect.QueryBuilder().Select(namespace).
		From(q("run_details") + " AS r").
		LeftJoin(fmt.Sprintf("%s AS e ON %s = %s", q("experiments"), experiment("UUID"), experimentID)).
		Where(sq.Eq{run("UUID"): runID}).ToSql()
	if err != nil {
		return "", err
	}
	var owner string
	err = db.QueryRow(query, args...).Scan(&owner)
	return owner, err
}

func (s *TaskStore) validateCacheProducer(db cacheProvenanceQueryer, runID string, state model.TaskStatus, fingerprint, producerID string) error {
	if state != model.TaskStatus(apiv2.PipelineTask_CACHED) || fingerprint == "" || producerID == "" {
		return util.NewInvalidInputError("A cache producer requires a CACHED task, a fingerprint, and a producer ID")
	}
	ineligible := util.NewInvalidInputError("The cache producer is not eligible for this task")
	q := s.dbDialect.QuoteIdentifier
	producer := s.eligibleCacheProducers(fingerprint, q("UUID"), q("RunUUID")).Where(sq.Eq{q("UUID"): producerID})
	var namespace string
	if common.IsMultiUserMode() {
		var err error
		namespace, err = s.cacheRunNamespace(db, runID)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && (namespace == "" || namespace == model.NoNamespace)) {
			return ineligible
		}
		if err != nil {
			return util.NewInternalServerError(err, "Failed to resolve the cache consumer's namespace")
		}
		producer = producer.Where(sq.Eq{q("Namespace"): namespace})
	}
	query, args, err := producer.ToSql()
	if err != nil {
		return util.NewInternalServerError(err, "Failed to build cache producer validation query")
	}
	var storedID, producerRunID string
	err = db.QueryRow(query, args...).Scan(&storedID, &producerRunID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && storedID != producerID) {
		return ineligible
	}
	if err != nil {
		return util.NewInternalServerError(err, "Failed to validate cache producer")
	}
	if namespace != "" && producerRunID != runID {
		owner, err := s.cacheRunNamespace(db, producerRunID)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && owner != namespace) {
			return ineligible
		}
		if err != nil {
			return util.NewInternalServerError(err, "Failed to resolve the cache producer's namespace")
		}
	}
	return nil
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

	selectCols := append([]string{q("req") + "." + q("req_id")}, s.taskProjection(tableName)...)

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
			task, err := scanTaskRowWithProvenance(scanner)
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
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	// Build SELECT query
	sqlStr, args, err := qb.
		Select(s.taskProjection("")...).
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

	task, err := scanTaskRowWithProvenance(row)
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

func extractPodUIDs(pods model.JSONSlice) []string {
	var uids []string
	for _, item := range pods {
		switch p := item.(type) {
		case map[string]interface{}:
			if uid, ok := p["uid"].(string); ok && uid != "" {
				uids = append(uids, uid)
			} else if uid, ok := p["Uid"].(string); ok && uid != "" {
				uids = append(uids, uid)
			}
		case *apiv2.PipelineTask_TaskPod:
			if p != nil && p.GetUid() != "" {
				uids = append(uids, p.GetUid())
			}
		}
	}
	return uids
}

func extractPodNames(pods model.JSONSlice) []string {
	var names []string
	for _, item := range pods {
		switch p := item.(type) {
		case map[string]interface{}:
			if name, ok := p["name"].(string); ok && name != "" {
				names = append(names, name)
			} else if name, ok := p["Name"].(string); ok && name != "" {
				names = append(names, name)
			}
		case *apiv2.PipelineTask_TaskPod:
			if p != nil && p.GetName() != "" {
				names = append(names, p.GetName())
			}
		}
	}
	return names
}

func slicesOverlap(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if x == y {
				return true
			}
		}
	}
	return false
}

func extractRetiredPodUIDs(attrs model.JSONData) []string {
	if attrs == nil {
		return nil
	}
	raw, ok := attrs["retired_pod_uids"].([]interface{})
	if !ok {
		return nil
	}
	var uids []string
	for _, item := range raw {
		if s, ok := item.(string); ok && s != "" {
			uids = append(uids, s)
		}
	}
	return uids
}

type podRecord struct {
	name       string
	uid        string
	isExecutor bool
}

func extractPodRecords(pods model.JSONSlice) []podRecord {
	var records []podRecord
	for _, item := range pods {
		switch p := item.(type) {
		case map[string]interface{}:
			var r podRecord
			if name, ok := p["name"].(string); ok {
				r.name = name
			} else if name, ok := p["Name"].(string); ok {
				r.name = name
			}
			if uid, ok := p["uid"].(string); ok {
				r.uid = uid
			} else if uid, ok := p["Uid"].(string); ok {
				r.uid = uid
			}
			var typeVal interface{}
			if t, ok := p["type"]; ok {
				typeVal = t
			} else if t, ok := p["Type"]; ok {
				typeVal = t
			}
			if typeVal != nil {
				s := fmt.Sprint(typeVal)
				switch {
				case s == apiv2.PipelineTask_EXECUTOR.String() || s == "EXECUTOR" || s == "2":
					r.isExecutor = true
				case s == apiv2.PipelineTask_DRIVER.String() || s == "DRIVER" || s == "1":
					r.isExecutor = false
				default:
					r.isExecutor = !strings.Contains(r.name, "-driver")
				}
			} else {
				r.isExecutor = !strings.Contains(r.name, "-driver")
			}
			if r.name != "" || r.uid != "" {
				records = append(records, r)
			}
		case *apiv2.PipelineTask_TaskPod:
			if p != nil {
				r := podRecord{
					name: p.GetName(),
					uid:  p.GetUid(),
				}
				switch p.GetType() {
				case apiv2.PipelineTask_EXECUTOR:
					r.isExecutor = true
				case apiv2.PipelineTask_DRIVER:
					r.isExecutor = false
				default:
					r.isExecutor = !strings.Contains(r.name, "-driver")
				}
				if r.name != "" || r.uid != "" {
					records = append(records, r)
				}
			}
		}
	}
	return records
}

func filterExecutorPods(records []podRecord) []podRecord {
	var executors []podRecord
	for _, r := range records {
		if r.isExecutor {
			executors = append(executors, r)
		}
	}
	return executors
}

type executorAttemptRelation int

const (
	attemptSame executorAttemptRelation = iota
	attemptOlder
	attemptNewer
)

func podsMatch(p1, p2 podRecord) bool {
	if p1.uid != "" && p2.uid != "" {
		return p1.uid == p2.uid
	}
	if p1.name != "" && p2.name != "" {
		return p1.name == p2.name
	}
	return false
}

// compareExecutorAttempts tells whether an update comes from the active attempt, an older one or
// a newer one. Executor pods identify the attempt. A task that has no executor pod on either side
// is identified by its driver pods instead, so a retried driver pod (for example after an
// eviction) can take over a driver-only row while a late callback from the old driver is
// still rejected.
func compareExecutorAttempts(oldPods, newPods model.JSONSlice) executorAttemptRelation {
	oldRecords := extractPodRecords(oldPods)
	newRecords := extractPodRecords(newPods)
	oldExecutors := filterExecutorPods(oldRecords)
	newExecutors := filterExecutorPods(newRecords)

	if len(newExecutors) == 0 {
		if len(oldExecutors) == 0 {
			return compareLatestPod(filterDriverPods(oldRecords), filterDriverPods(newRecords))
		}
		return attemptSame
	}
	if len(oldExecutors) == 0 {
		return attemptNewer
	}
	return compareLatestPod(oldExecutors, newExecutors)
}

// compareLatestPod compares the latest incoming pod with the recorded pods of one kind.
func compareLatestPod(oldPods, newPods []podRecord) executorAttemptRelation {
	if len(newPods) == 0 || len(oldPods) == 0 {
		return attemptSame
	}
	latestNew := newPods[len(newPods)-1]
	if podsMatch(latestNew, oldPods[len(oldPods)-1]) {
		return attemptSame
	}
	for _, oldPod := range oldPods {
		if podsMatch(latestNew, oldPod) {
			return attemptOlder
		}
	}
	return attemptNewer
}

func filterDriverPods(records []podRecord) []podRecord {
	var drivers []podRecord
	for _, r := range records {
		if !r.isExecutor {
			drivers = append(drivers, r)
		}
	}
	return drivers
}

func isTerminalTaskState(state model.TaskStatus) bool {
	switch apiv2.PipelineTask_TaskState(state) {
	case apiv2.PipelineTask_SUCCEEDED,
		apiv2.PipelineTask_FAILED,
		apiv2.PipelineTask_SKIPPED,
		apiv2.PipelineTask_CACHED:
		return true
	default:
		return false
	}
}

func isStructuralTaskType(t model.TaskType) bool {
	switch apiv2.PipelineTask_TaskType(t) {
	case apiv2.PipelineTask_ROOT,
		apiv2.PipelineTask_DAG,
		apiv2.PipelineTask_LOOP,
		apiv2.PipelineTask_CONDITION,
		apiv2.PipelineTask_CONDITION_BRANCH:
		return true
	default:
		return false
	}
}

func (s *TaskStore) hasNonSuccessfulChildren(tx *sql.Tx, parentUUID string) (bool, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	sqlStr, args, err := qb.
		Select(q("State")).
		From(q(tableName)).
		Where(sq.Eq{q("ParentTaskUUID"): parentUUID}).
		ToSql()
	if err != nil {
		return false, err
	}
	rows, err := tx.Query(sqlStr, args...)
	if err != nil {
		return false, err
	}
	defer rows.Close()

	for rows.Next() {
		var state int32
		if err := rows.Scan(&state); err != nil {
			return false, err
		}
		taskState := apiv2.PipelineTask_TaskState(state)
		if taskState == apiv2.PipelineTask_FAILED ||
			taskState == apiv2.PipelineTask_RUNNING ||
			taskState == apiv2.PipelineTask_RUNTIME_STATE_UNSPECIFIED {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return false, nil
}

// UpdateTask updates an existing task in the tasks table and returns the updated task.
// Uses row-level locking to prevent race conditions when multiple concurrent updates
// try to modify the same task (e.g., loop iterations propagating parameters to parent task).
func (s *TaskStore) UpdateTask(new *model.Task) (*model.Task, error) {
	return s.updateTask(new, nil, -1)
}

// TaskAttemptGuard names the attempt of a task that a conditional update may touch.
type TaskAttemptGuard struct {
	// State is the state the stored task must still be in.
	State model.TaskStatus
	// ExecutorPod is the name of the executor pod that must still be the latest one recorded on
	// the stored task. A retry reset clears the pods, and a newer attempt records a different pod,
	// so a stale snapshot of an older attempt no longer matches. Empty only for the internal
	// state-only guard of UpdateTaskWithRetryFenceIfState, which skips the pod check.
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
	updated, err := s.updateTask(new, &guard, -1)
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

// UpdateTaskWithRetryFence updates an existing task in the tasks table with retry generation fencing.
// If expectedRetryGeneration >= 0, it first acquires a row-level lock on the run_details row
// and verifies that run_details.RetryGeneration matches expectedRetryGeneration.
func (s *TaskStore) UpdateTaskWithRetryFence(new *model.Task, expectedRetryGeneration int64) (*model.Task, error) {
	return s.updateTask(new, nil, expectedRetryGeneration)
}

// UpdateTaskWithRetryFenceIfState is UpdateTaskWithRetryFence for writers that decided the update
// from a snapshot: it applies only while the stored task is still in expectedState. applied is
// false, with no error, when another writer changed the state first.
func (s *TaskStore) UpdateTaskWithRetryFenceIfState(new *model.Task, expectedRetryGeneration int64, expectedState model.TaskStatus) (*model.Task, bool, error) {
	updated, err := s.updateTask(new, &TaskAttemptGuard{State: expectedState}, expectedRetryGeneration)
	if errors.Is(err, errTaskAttemptMismatch) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return updated, true, nil
}

// updateTask implements UpdateTask. When guard is not nil the update is skipped, and
// errTaskAttemptMismatch returned, unless the locked task matches the guard. When
// expectedRetryGeneration >= 0 the update is fenced to that retry generation.
func (s *TaskStore) updateTask(new *model.Task, guard *TaskAttemptGuard, expectedRetryGeneration int64) (*model.Task, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	if new == nil {
		return nil, util.NewInvalidInputError("Failed to update task: task cannot be nil")
	}
	if new.UUID == "" {
		return nil, util.NewInvalidInputError("Failed to update task: task ID cannot be empty")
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

	runUUID := new.RunUUID
	if runUUID == "" {
		runUUIDSQL, runUUIDArgs, err := qb.
			Select(q("RunUUID")).
			From(q(tableName)).
			Where(sq.Eq{q("UUID"): new.UUID}).
			ToSql()
		if err != nil {
			return nil, util.NewInternalServerError(err, "Failed to create query to get run UUID for task %s", new.UUID)
		}
		row := tx.QueryRow(runUUIDSQL, runUUIDArgs...)
		if err := row.Scan(&runUUID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, util.NewResourceNotFoundError("task", new.UUID)
			}
			return nil, util.NewInternalServerError(err, "Failed to get run UUID for task %s", new.UUID)
		}
	}

	// Lock run_details first when expectedRetryGeneration >= 0 to enforce atomic retry fencing
	// (lock ordering: run_details -> tasks).
	// For ordinary updates (expectedRetryGeneration < 0), read RetryGeneration without an exclusive
	// row lock to avoid serializing concurrent task updates within the same run.
	var currentRetryGeneration sql.NullInt64
	lockRunSQL, lockRunArgs, err := qb.
		Select(q("RetryGeneration")).
		From(q("run_details")).
		Where(sq.Eq{q("UUID"): runUUID}).
		ToSql()
	if err == nil {
		if expectedRetryGeneration >= 0 {
			lockRunSQL = s.dbDialect.SelectForUpdate(lockRunSQL)
		}
		if err := tx.QueryRow(lockRunSQL, lockRunArgs...).Scan(&currentRetryGeneration); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, util.NewInternalServerError(err, "Failed to query run_details for task update: %v", err)
		}
	}

	if expectedRetryGeneration >= 0 {
		if currentRetryGeneration.Int64 != expectedRetryGeneration {
			return nil, util.NewConflictServerError(
				fmt.Errorf("stale retry generation: expected %d, got %d", expectedRetryGeneration, currentRetryGeneration.Int64),
				"Task update rejected due to stale retry generation for run %s", runUUID,
			)
		}
	}

	// Get the current task state with a row-level lock (SELECT ... FOR UPDATE)
	// This prevents other concurrent updates from reading the same old state
	lockedOld, err := s.getTaskForUpdate(tx, new.UUID)
	if err != nil {
		return nil, err
	}
	if guard != nil {
		if lockedOld.State != guard.State {
			return nil, errTaskAttemptMismatch
		}
		if guard.ExecutorPod != "" {
			latestPod, err := latestExecutorPodName(lockedOld.Pods)
			if err != nil {
				return nil, util.NewInternalServerError(err, "Failed to read pods of task %s", new.UUID)
			}
			if latestPod != guard.ExecutorPod {
				return nil, errTaskAttemptMismatch
			}
		}
	}
	// A guard naming the executor pod was just checked against the locked row, so it is valid
	// evidence of the current attempt even when the update itself carries no pods.
	attemptVerified := guard != nil && guard.ExecutorPod != ""

	oldUIDs := extractPodUIDs(lockedOld.Pods)
	newUIDs := extractPodUIDs(new.Pods)
	oldNames := extractPodNames(lockedOld.Pods)
	newNames := extractPodNames(new.Pods)

	retiredUIDs := extractRetiredPodUIDs(lockedOld.TypeAttrs)
	isRetried := currentRetryGeneration.Int64 > 0 || len(retiredUIDs) > 0

	attemptRel := compareExecutorAttempts(lockedOld.Pods, new.Pods)

	// 0. Check against retired pod UIDs from prior retry attempts
	if len(newUIDs) > 0 {
		if slicesOverlap(newUIDs, retiredUIDs) {
			return nil, util.NewConflictServerError(
				fmt.Errorf("stale task update: incoming pods %v contain retired pod UID", newUIDs),
				"Task update rejected due to pod identity mismatch: retired pod identity for task %s", new.UUID,
			)
		}
	}

	// Reject delayed callbacks from older executor attempts
	if attemptRel == attemptOlder {
		return nil, util.NewConflictServerError(
			fmt.Errorf("stale task update: incoming executor pod is from an older attempt than active executor pod for task %s", new.UUID),
			"Task update rejected due to stale executor attempt for task %s", new.UUID,
		)
	}

	// 1. Verify active attempt pod identity.
	// When pod UIDs are present on both sides, match strictly on pod UIDs to prevent
	// pod name reuse across retries from accepting stale callbacks.
	switch {
	case len(oldUIDs) > 0 && len(newUIDs) > 0:
		if !slicesOverlap(newUIDs, oldUIDs) && attemptRel != attemptNewer {
			return nil, util.NewConflictServerError(
				fmt.Errorf("stale task update: incoming pods %v do not match active pods %v", newUIDs, oldUIDs),
				"Task update rejected due to pod identity mismatch for task %s", new.UUID,
			)
		}
	case len(oldUIDs) > 0 && len(newUIDs) == 0:
		// When the active attempt has registered pod UIDs, incoming callbacks cannot be verified by UID.
		// On retried tasks (where stale callbacks from prior attempts could reuse pod names or omit pod identity),
		// reject unfenced terminal updates because unverified callers could overwrite the active retry attempt's state.
		isTerminal := isTerminalTaskState(new.State) || new.FinishedInSec > 0
		if isRetried && expectedRetryGeneration < 0 && isTerminal && !attemptVerified {
			return nil, util.NewConflictServerError(
				fmt.Errorf("stale task update: terminal update rejected because incoming update lacks pod UID while active task has pod UIDs %v", oldUIDs),
				"Task update rejected due to unverified pod identity for task %s", new.UUID,
			)
		}
		// For non-terminal updates (or unretried tasks) that include pod names, ensure the pod name matches the active attempt.
		if len(oldNames) > 0 && len(newNames) > 0 && !slicesOverlap(newNames, oldNames) && attemptRel != attemptNewer {
			return nil, util.NewConflictServerError(
				fmt.Errorf("stale task update: incoming pod names %v do not match active pod names %v", newNames, oldNames),
				"Task update rejected due to pod identity mismatch for task %s", new.UUID,
			)
		}
	case len(oldNames) > 0 && len(newNames) > 0:
		if !slicesOverlap(newNames, oldNames) && attemptRel != attemptNewer {
			return nil, util.NewConflictServerError(
				fmt.Errorf("stale task update: incoming pod names %v do not match active pod names %v", newNames, oldNames),
				"Task update rejected due to pod identity mismatch for task %s", new.UUID,
			)
		}
	}

	// 2. Intra-attempt terminal state protection and retry recovery:
	// For ordinary callbacks (expectedRetryGeneration < 0):
	// - Terminal states (SUCCEEDED, SKIPPED, CACHED) cannot regress to RUNNING.
	// - For structural tasks (DAG, ROOT, etc.): which have no executor pods of their own, recovery from FAILED to SUCCEEDED
	//   is permitted when validated that all children in the database are successful (no failed or running children).
	// - For runtime tasks: within the same attempt (attemptSame), FAILED is irreversible: cannot regress to RUNNING or overwrite with SUCCEEDED.
	// - For runtime tasks: across automatic executor retries (attemptNewer), a newer executor attempt can recover a FAILED task to RUNNING or SUCCEEDED.
	if expectedRetryGeneration < 0 && isTerminalTaskState(lockedOld.State) {
		if lockedOld.State != model.TaskStatus(apiv2.PipelineTask_FAILED) {
			if new.State == model.TaskStatus(apiv2.PipelineTask_RUNNING) {
				oldStateStr := apiv2.PipelineTask_TaskState(lockedOld.State).String()
				return nil, util.NewConflictServerError(
					fmt.Errorf("stale task update: cannot regress terminal task %s (state %s) to RUNNING", new.UUID, oldStateStr),
					"Task update rejected because task %s is already in terminal state %s", new.UUID, oldStateStr,
				)
			}
		}

		if lockedOld.State == model.TaskStatus(apiv2.PipelineTask_FAILED) {
			if isStructuralTaskType(lockedOld.Type) {
				if new.State == model.TaskStatus(apiv2.PipelineTask_SUCCEEDED) {
					hasNonSuccess, err := s.hasNonSuccessfulChildren(tx, new.UUID)
					if err != nil {
						return nil, util.NewInternalServerError(err, "Failed to validate children for structural task %s", new.UUID)
					}
					if hasNonSuccess {
						return nil, util.NewConflictServerError(
							fmt.Errorf("stale task update: structural task %s still has failed or running children", new.UUID),
							"Task update rejected because structural task %s has incomplete or failed children", new.UUID,
						)
					}
				}
			} else {
				if attemptRel != attemptNewer {
					if new.State == model.TaskStatus(apiv2.PipelineTask_RUNNING) {
						return nil, util.NewConflictServerError(
							fmt.Errorf("stale task update: cannot regress terminal task %s (state FAILED) to RUNNING within same attempt", new.UUID),
							"Task update rejected because task %s is already in terminal state FAILED", new.UUID,
						)
					}
					if new.State == model.TaskStatus(apiv2.PipelineTask_SUCCEEDED) {
						return nil, util.NewConflictServerError(
							fmt.Errorf("stale task update: cannot overwrite FAILED state with SUCCEEDED for task %s within same attempt", new.UUID),
							"Task update rejected because task %s has already failed", new.UUID,
						)
					}
				}
			}
		}
	}

	// 3. Retry gap protection:
	// If the run has been retried (RetryGeneration > 0 or retired UIDs present), the task was reset for retry
	// (RUNNING with empty pods), and an unfenced ordinary callback (expectedRetryGeneration < 0)
	// tries to write a terminal state before the retry attempt has registered an active pod,
	// it is a stale terminal callback from the prior attempt.
	// A genuine pod-registration update must register the new attempt in non-terminal (RUNNING)
	// state without a completion timestamp. A callback attempting to mark the task terminal
	// while no active pod has registered is rejected, regardless of whether it carries pod information.
	// Note: Structural tasks (DAG, LOOP, ROOT, CONDITION) do not register pods.
	if isRetried &&
		expectedRetryGeneration < 0 &&
		len(oldUIDs) == 0 &&
		len(oldNames) == 0 &&
		!isStructuralTaskType(lockedOld.Type) &&
		lockedOld.State == model.TaskStatus(apiv2.PipelineTask_RUNNING) {
		isTerminal := isTerminalTaskState(new.State) || new.FinishedInSec > 0
		if isTerminal {
			return nil, util.NewConflictServerError(
				fmt.Errorf("stale task update: terminal update rejected because task %s is waiting for retry pod to register", new.UUID),
				"Task update rejected because task %s was reset for retry and has not registered an active pod for generation %d",
				new.UUID, currentRetryGeneration.Int64,
			)
		}
	}

	// 4. Defense-in-depth: Reject updates whose completion time predates the attempt start time.
	if new.FinishedInSec > 0 && lockedOld.StartedInSec > 0 && new.FinishedInSec < lockedOld.StartedInSec {
		return nil, util.NewConflictServerError(
			fmt.Errorf("stale task update: finish time %d predates retry start %d", new.FinishedInSec, lockedOld.StartedInSec),
			"Task update rejected because it predates the current retry attempt for task %s", new.UUID,
		)
	}

	// Use the locked version for merging instead of the 'old' parameter
	// This ensures we merge against the most recent state

	// Build SET map dynamically so we only update provided fields.
	setMap := sq.Eq{}

	// Simple scalar/string fields: update if non-empty OR explicitly zero is meaningful.
	// For strings: only update when not empty to avoid erasing existing values unintentionally.
	if new.Namespace != "" {
		setMap[q("Namespace")] = new.Namespace
	}
	if new.RunUUID != "" {
		setMap[q("RunUUID")] = new.RunUUID
	}
	hasCachedTaskColumn, err := s.refreshCachedTaskColumn(tx)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to inspect cache provenance schema")
	}
	if hasCachedTaskColumn && new.CachedTaskUUID != nil {
		producerID := *new.CachedTaskUUID
		if producerID == lockedOld.UUID {
			return nil, util.NewInvalidInputError("A task cannot be its own cache producer")
		}
		// A driver replay can select a newer hit for the same fingerprint.
		// Validate a new reference while allowing an unchanged one to be echoed.
		if lockedOld.CachedTaskUUID == nil || producerID == "" || producerID != *lockedOld.CachedTaskUUID {
			runID, state, fingerprint := lockedOld.RunUUID, lockedOld.State, lockedOld.Fingerprint
			if new.RunUUID != "" {
				runID = new.RunUUID
			}
			if new.State != 0 {
				state = new.State
			}
			if new.Fingerprint != "" {
				fingerprint = new.Fingerprint
			}
			if err := s.validateCacheProducer(tx, runID, state, fingerprint, producerID); err != nil {
				return nil, err
			}
			setMap[q("CachedTaskUUID")] = producerID
		}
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
	if new.FinishedInSec != 0 {
		setMap[q("FinishedInSec")] = new.FinishedInSec
	} else if new.State == model.TaskStatus(apiv2.PipelineTask_RUNNING) {
		setMap[q("FinishedInSec")] = int64(0)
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
		podsToSave := new.Pods
		if attemptRel == attemptNewer && len(lockedOld.Pods) > 0 {
			if !slicesOverlap(extractPodNames(new.Pods), extractPodNames(lockedOld.Pods)) &&
				!slicesOverlap(extractPodUIDs(new.Pods), extractPodUIDs(lockedOld.Pods)) {
				merged := make(model.JSONSlice, 0, len(lockedOld.Pods)+len(new.Pods))
				merged = append(merged, lockedOld.Pods...)
				merged = append(merged, new.Pods...)
				podsToSave = merged
			}
		}
		if b, err := json.Marshal(podsToSave); err == nil {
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
		if lockedOld.TypeAttrs != nil && lockedOld.TypeAttrs["retired_pod_uids"] != nil && new.TypeAttrs["retired_pod_uids"] == nil {
			new.TypeAttrs["retired_pod_uids"] = lockedOld.TypeAttrs["retired_pod_uids"]
		}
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

// GetRetryTaskIDs avoids loading task payloads and artifacts for successful
// siblings. ResetTasksForRetry checks state again while holding the row locks.
func (s *TaskStore) GetRetryTaskIDs(ctx context.Context, runUUID string) ([]string, error) {
	q := s.dbDialect.QuoteIdentifier
	query, args, err := s.dbDialect.QueryBuilder().
		Select(q("UUID")).From(q(tableName)).
		Where(sq.Eq{q("RunUUID"): runUUID}).
		Where(sq.NotEq{q("State"): []apiv2.PipelineTask_TaskState{
			apiv2.PipelineTask_SUCCEEDED, apiv2.PipelineTask_CACHED, apiv2.PipelineTask_SKIPPED,
		}}).ToSql()
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		if id != "" {
			ids = append(ids, id)
		}
	}
	return ids, rows.Err()
}

func (s *TaskStore) ResetTasksForRetry(runUUID string, retryGeneration int64, taskIDs []string) error {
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

	// Lock the run first so an older retry claimant cannot reset a newer attempt.
	runSQL, runArgs, err := qb.Select(q("RetryGeneration")).From(q("run_details")).Where(sq.Eq{q("UUID"): runUUID}).ToSql()
	if err != nil {
		return err
	}
	var generation int64
	if err := tx.QueryRow(s.dbDialect.SelectForUpdate(runSQL), runArgs...).Scan(&generation); err != nil {
		return err
	}
	if generation != retryGeneration {
		return util.NewFailedPreconditionError(fmt.Errorf("retry generation changed"), "Retry task reset is stale")
	}

	sqlStr, args, err := qb.
		Select(s.taskProjection("")...).
		From(q(tableName)).
		Where(sq.Eq{q("UUID"): taskIDs, q("RunUUID"): runUUID}).
		OrderBy(q("CreatedAtInSec")+" ASC", q("UUID")+" ASC").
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
		task, err := scanTaskRowWithProvenance(rows)
		if err != nil {
			return util.NewInternalServerError(err, "Failed to scan retry task for reset: %v", err.Error())
		}
		tasks = append(tasks, task)
	}
	if err := rows.Err(); err != nil {
		return util.NewInternalServerError(err, "Failed while reading retry tasks for reset: %v", err.Error())
	}

	if err := rows.Close(); err != nil {
		return err
	}
	if len(tasks) != len(taskIDs) {
		return fmt.Errorf("retry task does not belong to run %s", runUUID)
	}
	if err := hydrateArtifactsForTasks(tx, tasks, s.dbDialect); err != nil {
		return err
	}
	// An empty snapshot still fences duplicate delivery of the same reset.
	markerSQL, markerArgs, err := qb.Select(q("TaskID")).From(q("task_log_history")).
		Where(sq.Eq{q("TaskID"): taskIDs, q("BeforeRetryGeneration"): retryGeneration, q("RunUUID"): runUUID}).ToSql()
	if err != nil {
		return err
	}
	markerRows, err := tx.Query(markerSQL, markerArgs...)
	if err != nil {
		return err
	}
	resetTasks := map[string]bool{}
	for markerRows.Next() {
		var id string
		if err := markerRows.Scan(&id); err != nil {
			markerRows.Close()
			return err
		}
		resetTasks[id] = true
	}
	markerErr := markerRows.Err()
	markerRows.Close()
	if markerErr != nil {
		return markerErr
	}
	hasCachedTaskColumn, err := s.refreshCachedTaskColumn(tx)
	if err != nil {
		return util.NewInternalServerError(err, "Failed to inspect cache provenance schema")
	}
	retryStartedAt := s.time.Now().Unix()
	emptyJSONArray := "[]"
	for _, task := range tasks {
		// A committed snapshot is the idempotency marker for this retry boundary.
		if resetTasks[task.UUID] {
			continue
		}
		switch task.State {
		case model.TaskStatus(apiv2.PipelineTask_SUCCEEDED), model.TaskStatus(apiv2.PipelineTask_CACHED), model.TaskStatus(apiv2.PipelineTask_SKIPPED):
			continue
		}
		encoded, err := json.Marshal(retryLogSnapshot(task, retryStartedAt))
		if err != nil {
			return err
		}
		insertSQL, insertArgs, err := qb.Insert(q("task_log_history")).Columns(q("TaskID"), q("BeforeRetryGeneration"), q("RunUUID"), q("Snapshot")).Values(task.UUID, retryGeneration, runUUID, string(encoded)).ToSql()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(insertSQL, insertArgs...); err != nil {
			return err
		}
		deleteSQL, deleteArgs, err := qb.Delete(q("artifact_tasks")).Where(sq.Eq{q("TaskID"): task.UUID, q("RunUUID"): runUUID}).ToSql()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(deleteSQL, deleteArgs...); err != nil {
			return err
		}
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

		prevUIDs := extractPodUIDs(task.Pods)
		mergedTypeAttrs := task.TypeAttrs
		if mergedTypeAttrs == nil {
			mergedTypeAttrs = make(model.JSONData)
		}
		if len(prevUIDs) > 0 {
			mergedTypeAttrs["retired_pod_uids"] = append(extractRetiredPodUIDs(mergedTypeAttrs), prevUIDs...)
		}
		typeAttrsBytes, err := json.Marshal(mergedTypeAttrs)
		if err != nil {
			return util.NewInternalServerError(err, "Failed to marshal retry task type attributes")
		}

		values := sq.Eq{
			q("State"):             model.TaskStatus(apiv2.PipelineTask_RUNNING),
			q("StartedInSec"):      retryStartedAt,
			q("FinishedInSec"):     0,
			q("StatusMetadata"):    nil,
			q("pods"):              emptyJSONArray,
			q("OutputParameters"):  emptyJSONArray,
			q("StateHistory"):      string(historyBytes),
			q("LifecycleMessage"):  nil,
			q("LifecycleCategory"): nil,
			q("TypeAttrs"):         string(typeAttrsBytes),
		}
		if hasCachedTaskColumn {
			values[q("CachedTaskUUID")] = nil
		}
		updateSQL, updateArgs, err := qb.Update(q(tableName)).SetMap(values).
			Where(sq.Eq{q("UUID"): task.UUID}).ToSql()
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
		Select(s.taskProjection("")...).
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
	if tx == nil {
		ownTx, err := s.db.Begin()
		if err != nil {
			return err
		}
		defer ownTx.Rollback()
		if err := s.DeleteTasksForRun(ownTx, runUUID); err != nil {
			return err
		}
		return ownTx.Commit()
	}

	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	historySQL, historyArgs, err := qb.Delete(q("task_log_history")).Where(sq.Eq{q("RunUUID"): runUUID}).ToSql()
	if err != nil {
		return err
	}
	if _, err := tx.Exec(historySQL, historyArgs...); err != nil {
		return err
	}

	deleteSQL, deleteArgs, err := qb.Delete(q(tableName)).Where(sq.Eq{q("RunUUID"): runUUID}).ToSql()
	if err != nil {
		return util.NewInternalServerError(err, "Failed to create query to delete tasks for run: %s", runUUID)
	}

	result, err := tx.Exec(deleteSQL, deleteArgs...)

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

// These private snapshots are never decoded by current task, run or cache reads.
// The retry claim is a deduplication key on the row, not an accepted attempt ID.
type taskLogSnapshot struct {
	ArchivedAt    int64              `json:"archivedAt"`
	StartedAt     int64              `json:"startedAt,omitempty"`
	FinishedAt    int64              `json:"finishedAt,omitempty"`
	State         model.TaskStatus   `json:"state"`
	Pods          model.JSONSlice    `json:"pods,omitempty"`
	DriverLogsURI string             `json:"driverLogsUri,omitempty"`
	LogArtifacts  []taskLogReference `json:"logArtifacts,omitempty"`
}

type taskLogReference struct {
	Key        string  `json:"key"`
	ArtifactID string  `json:"artifactId"`
	URI        *string `json:"uri,omitempty"`
}

func retryLogSnapshot(task *model.Task, archivedAt int64) *taskLogSnapshot {
	snapshot := &taskLogSnapshot{
		ArchivedAt: archivedAt, StartedAt: task.StartedInSec, FinishedAt: task.FinishedInSec,
		State: task.State, Pods: task.Pods,
	}
	// Extract only the log URI. Newer servers may have added unrelated status fields.
	for _, key := range []string{"customProperties", "custom_properties"} {
		properties, _ := task.StatusMetadata[key].(map[string]any)
		if uri, ok := properties["driver_logs_uri"].(string); ok {
			snapshot.DriverLogsURI = uri
			break
		}
	}
	for _, h := range task.OutputArtifactsHydrated {
		if h.Value == nil || (h.Key != "executor-logs" && h.Key != "driver-logs") {
			continue
		}
		snapshot.LogArtifacts = append(snapshot.LogArtifacts, taskLogReference{Key: h.Key, ArtifactID: h.Value.UUID, URI: h.Value.URI})
	}
	return snapshot
}
