// Copyright 2025 The Kubeflow Authors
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
// limitations under the License.

// Package storage provides the storage layer for the API server.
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
	"sort"
	"strconv"

	sq "github.com/Masterminds/squirrel"
	"github.com/golang/glog"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/apiserver/list"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
)

const artifactTableName = "artifacts"

var artifactColumns = []string{
	"UUID",
	"Namespace",
	"Type",
	"URI",
	"URIHash",
	"Name",
	"Description",
	"CreatedAtInSec",
	"LastUpdateInSec",
	"Metadata",
	"NumberValue",
	"IdentityKey",
}

// artifactURIHash returns the SHA-256 hex digest of uri, or "" when uri is empty.
func artifactURIHash(uri string) string {
	if uri == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(uri))
	return hex.EncodeToString(sum[:])
}

func computeArtifactWriteIdentity(
	namespace, runUUID, taskID, operationID string,
) (string, error) {
	var identity bytes.Buffer

	for _, value := range []string{
		namespace,
		runUUID,
		taskID,
		operationID,
	} {
		if err := writeLengthPrefixedString(&identity, value); err != nil {
			return "", err
		}
	}

	digest := sha256.Sum256(identity.Bytes())
	return hex.EncodeToString(digest[:]), nil
}

func computeArtifactWritePayloadHash(
	artifact *model.Artifact,
	artifactTask *model.ArtifactTask,
) (string, error) {
	if artifact == nil {
		return "", fmt.Errorf("artifact is nil")
	}
	if artifactTask == nil {
		return "", fmt.Errorf("artifact task is nil")
	}

	var payload bytes.Buffer

	if err := binary.Write(&payload, binary.BigEndian, int32(artifact.Type)); err != nil {
		return "", err
	}

	if artifact.URI == nil {
		if err := binary.Write(&payload, binary.BigEndian, uint8(0)); err != nil {
			return "", err
		}
	} else {
		if err := binary.Write(&payload, binary.BigEndian, uint8(1)); err != nil {
			return "", err
		}
		if err := writeLengthPrefixedString(&payload, *artifact.URI); err != nil {
			return "", err
		}
	}

	if err := writeLengthPrefixedString(&payload, artifact.Name); err != nil {
		return "", err
	}

	if err := writeLengthPrefixedString(&payload, artifact.Description); err != nil {
		return "", err
	}

	metadataBytes, err := canonicalArtifactMetadataBytes(artifact.Metadata)
	if err != nil {
		return "", err
	}
	if err := writeLengthPrefixedString(&payload, string(metadataBytes)); err != nil {
		return "", err
	}

	if artifact.NumberValue == nil {
		if err := binary.Write(&payload, binary.BigEndian, uint8(0)); err != nil {
			return "", err
		}
	} else {
		if err := binary.Write(&payload, binary.BigEndian, uint8(1)); err != nil {
			return "", err
		}
		if err := binary.Write(&payload, binary.BigEndian, *artifact.NumberValue); err != nil {
			return "", err
		}
	}

	// Include the logical artifact-task payload, but not generated identifiers.
	// Producer is left out: its task name is read from the current task row, and
	// its iteration is already covered by Iteration.
	if err := binary.Write(&payload, binary.BigEndian, int32(artifactTask.Type)); err != nil {
		return "", err
	}

	if err := binary.Write(&payload, binary.BigEndian, artifactTask.Iteration); err != nil {
		return "", err
	}

	if err := writeLengthPrefixedString(&payload, artifactTask.ArtifactKey); err != nil {
		return "", err
	}

	digest := sha256.Sum256(payload.Bytes())
	return hex.EncodeToString(digest[:]), nil
}

// Ensure that ClientManager implements the resource.ClientManagerInterface interface.
var _ ArtifactStoreInterface = &ArtifactStore{}

type ArtifactStoreInterface interface {
	// CreateArtifact creates an artifact entry in the database.
	CreateArtifact(artifact *model.Artifact) (*model.Artifact, error)

	// CreateArtifactWithTask atomically creates an artifact row and its output link.
	CreateArtifactWithTask(
		artifact *model.Artifact,
		artifactTask *model.ArtifactTask,
		operationID string,
	) (*model.Artifact, *model.ArtifactTask, error)

	// CreateArtifactsWithTasks atomically creates a batch of artifacts and output links.
	CreateArtifactsWithTasks(
		artifacts []*model.Artifact,
		artifactTasks []*model.ArtifactTask,
		operationIDs []string,
	) ([]*model.Artifact, []*model.ArtifactTask, error)

	// FindOrCreateArtifactWithTask atomically reuses an existing artifact that matches the
	// stable reuse identity, or creates one when no match exists. Concurrent callers that
	// race on the same identity share one artifact row and each still get their own link.
	FindOrCreateArtifactWithTask(*model.Artifact, *model.ArtifactTask) (*model.Artifact, *model.ArtifactTask, error)

	// GetArtifact fetches an artifact with a given id.
	GetArtifact(id string) (*model.Artifact, error)

	// GetArtifactsByIDs returns ownership summaries (UUID, namespace and name) keyed by requested ID.
	GetArtifactsByIDs(artifactIDs []string) (map[string]*model.Artifact, error)

	// GetArtifactsByURI fetches artifacts with exact Namespace + URI equality.
	GetArtifactsByURI(namespace, uri string) ([]*model.Artifact, error)

	// ListArtifacts fetches artifacts for given filtering and listing options.
	// It returns the current page of artifacts, the total count across all pages,
	// the next page token, and an error.
	ListArtifacts(filterContext *model.FilterContext, opts *list.Options) ([]*model.Artifact, int, string, error)
}

type ArtifactStore struct {
	dbDialect                       dialect.DBDialect
	db                              *sql.DB
	time                            util.TimeInterface
	uuid                            util.UUIDGeneratorInterface
	createArtifactTaskInTransaction func(tx *sql.Tx, artifactTask *model.ArtifactTask) (*model.ArtifactTask, error)
	createArtifactWriteIdentity     func(tx *sql.Tx, identity *model.ArtifactWriteIdentity) error
}

// NewArtifactStore creates a new ArtifactStore.
func NewArtifactStore(db *sql.DB, time util.TimeInterface, uuid util.UUIDGeneratorInterface, d dialect.DBDialect) *ArtifactStore {
	store := &ArtifactStore{
		dbDialect: d,
		db:        db,
		time:      time,
		uuid:      uuid,
	}
	store.createArtifactTaskInTransaction = func(tx *sql.Tx, artifactTask *model.ArtifactTask) (*model.ArtifactTask, error) {
		return createArtifactTaskWithExecutor(tx.Exec, store.uuid, artifactTask, store.dbDialect)
	}
	store.createArtifactWriteIdentity = func(tx *sql.Tx, identity *model.ArtifactWriteIdentity) error {
		return store.createArtifactWriteIdentityInTransaction(tx, identity)
	}
	return store
}

func (s *ArtifactStore) CreateArtifact(artifact *model.Artifact) (*model.Artifact, error) {
	return s.createArtifactWithExecutor(s.db.Exec, artifact)
}

func (s *ArtifactStore) createArtifactWithExecutor(
	exec func(string, ...any) (sql.Result, error),
	artifact *model.Artifact,
) (*model.Artifact, error) {
	id, err := s.uuid.NewRandom()
	if err != nil {
		return nil, util.NewInternalServerError(
			err,
			"Failed to create an artifact id",
		)
	}

	return s.createArtifactWithExecutorWithID(
		exec,
		artifact,
		id.String(),
	)
}

func (s *ArtifactStore) createArtifactWithExecutorWithID(
	exec func(string, ...any) (sql.Result, error),
	artifact *model.Artifact,
	artifactID string,
) (*model.Artifact, error) {
	created, row, err := s.prepareArtifactRow(artifact, artifactID)
	if err != nil {
		return nil, err
	}
	if err := insertArtifactRows(exec, s.dbDialect, artifactTableName, artifactColumns, [][]any{row}); err != nil {
		return nil, err
	}
	return created, nil
}

// prepareArtifactRow builds the returned copy and its values in artifactColumns order.
func (s *ArtifactStore) prepareArtifactRow(artifact *model.Artifact, artifactID string) (*model.Artifact, []any, error) {
	if artifactID == "" {
		return nil, nil, util.NewInvalidInputError("artifact id is required")
	}

	created := *artifact
	created.UUID = artifactID
	created.CreatedAtInSec = s.time.Now().Unix()
	created.LastUpdateInSec = created.CreatedAtInSec
	metadataJSON, err := created.Metadata.Value()
	if err != nil {
		return nil, nil, util.NewInternalServerError(err, "Failed to marshal artifact metadata")
	}

	uri := ""
	if created.URI != nil {
		uri = *created.URI
	}
	created.URIHash = artifactURIHash(uri)
	return &created, []any{
		created.UUID, created.Namespace, created.Type, created.URI, created.URIHash, created.Name,
		created.Description, created.CreatedAtInSec, created.LastUpdateInSec, metadataJSON,
		created.NumberValue, created.IdentityKey,
	}, nil
}

// Limit each statement to 768 bind parameters at most (64 artifacts with
// 12 columns). Flush large payloads earlier. A single large row goes alone.
const (
	maxArtifactInsertRows  = 64
	maxArtifactInsertBytes = 512 << 10
)

type artifactInsertBatch struct {
	artifacts [][]any
	links     [][]any
	bytes     int
}

func artifactPayloadBytes(row []any) int {
	size := 0
	for _, value := range row {
		switch v := value.(type) {
		case string:
			size += len(v)
		case *string:
			if v != nil {
				size += len(*v)
			}
		case []byte:
			size += len(v)
		}
	}
	return size
}

func (b *artifactInsertBatch) add(tx *sql.Tx, d dialect.DBDialect, artifact, link []any) error {
	size := artifactPayloadBytes(artifact) + artifactPayloadBytes(link)
	if len(b.links) == maxArtifactInsertRows || (len(b.links) > 0 && size > maxArtifactInsertBytes-b.bytes) {
		if err := b.flush(tx, d); err != nil {
			return err
		}
	}
	if artifact != nil {
		b.artifacts = append(b.artifacts, artifact)
	}
	b.links = append(b.links, link)
	b.bytes += size
	return nil
}

// Insert parents before their links, always on the caller's transaction.
func (b *artifactInsertBatch) flush(tx *sql.Tx, d dialect.DBDialect) error {
	if err := insertArtifactRows(tx.Exec, d, artifactTableName, artifactColumns, b.artifacts); err != nil {
		return err
	}
	if err := insertArtifactRows(tx.Exec, d, artifactTaskTableName, artifactTaskColumns, b.links); err != nil {
		return err
	}
	*b = artifactInsertBatch{}
	return nil
}

func insertArtifactRows(exec func(string, ...any) (sql.Result, error), d dialect.DBDialect, table string, columns []string, rows [][]any) error {
	if len(rows) == 0 {
		return nil
	}
	q := d.QuoteIdentifier
	builder := d.QueryBuilder().Insert(q(table)).Columns(dialect.QuoteAll(q, columns)...)
	for _, row := range rows {
		builder = builder.Values(row...)
	}
	query, args, err := builder.ToSql()
	if err != nil {
		return util.NewInternalServerError(err, "Failed to build insert for %s", table)
	}
	if _, err := exec(query, args...); err != nil {
		return util.NewInternalServerError(err, "Failed to insert into %s: %v", table, err)
	}
	return nil
}

func (s *ArtifactStore) getArtifactWriteResult(
	tx *sql.Tx,
	existingIdentity *model.ArtifactWriteIdentity,
	artifactTask *model.ArtifactTask,
	payloadHash string,
) (*model.Artifact, *model.ArtifactTask, error) {
	if existingIdentity.PayloadHash != payloadHash {
		return nil, nil, util.NewInvalidInputError(
			"Artifact write identity %q already exists with a different payload",
			existingIdentity.Identity,
		)
	}

	// Lock the run before the artifact and link rows. Retry cleanup locks the
	// run before deleting links, so both paths take locks in the same order.
	retryGeneration, runFound, err := lockRunRetryGeneration(tx, s.dbDialect, existingIdentity.RunUUID)
	if err != nil {
		return nil, nil, err
	}

	existingArtifact, err := s.getArtifactWithExecutor(
		tx,
		existingIdentity.ArtifactID,
	)
	if err != nil {
		return nil, nil, err
	}

	if existingArtifact == nil {
		return nil, nil, util.NewInternalServerError(
			fmt.Errorf(
				"artifact %q not found",
				existingIdentity.ArtifactID,
			),
			"Artifact write identity points to missing artifact",
		)
	}

	artifactTaskCopy := *artifactTask
	artifactTaskCopy.ArtifactID = existingArtifact.UUID

	existingArtifactTask, err :=
		s.getArtifactTaskByUniqueLinkWithExecutor(
			tx,
			&artifactTaskCopy,
		)
	if err != nil {
		return nil, nil, err
	}

	if existingArtifactTask == nil {
		missingLinkErr := fmt.Errorf(
			"artifact-task link for artifact %q not found",
			existingArtifact.UUID,
		)
		// Run retry cleanup deletes output links of reset tasks but keeps the
		// artifact and identity rows. It always runs after the retry claim has
		// committed a higher RetryGeneration, so a missing link on a retried run
		// is a stale attempt; on a never-retried run it is an inconsistency.
		if runFound && retryGeneration > 0 {
			return nil, nil, util.NewFailedPreconditionError(
				missingLinkErr,
				"Artifact write operation %q for task %s belongs to an attempt that a retry of run %s reset; its output is not re-attached. Discard this stale write and use a new operation_id for the new attempt",
				existingIdentity.OperationID,
				existingIdentity.TaskID,
				existingIdentity.RunUUID,
			)
		}
		return nil, nil, util.NewInternalServerError(
			missingLinkErr,
			"Artifact write identity points to missing artifact-task link",
		)
	}

	return existingArtifact, existingArtifactTask, nil
}

// lockRunsOfBatch locks the runs of a batch in sorted order before the batch
// inserts any row. A link insert takes a foreign-key lock on its run, so two
// batches that touch the same runs in different orders would deadlock unless
// both lock them in the same order first. This applies to every batch that
// carries an operation ID or touches more than one run. A legacy batch for a
// single run keeps the old path: it waits on at most one run lock, so it cannot
// be part of a lock-order cycle, and concurrent writes to that run keep their
// current concurrency.
func (s *ArtifactStore) lockRunsOfBatch(
	tx *sql.Tx,
	artifactTasks []*model.ArtifactTask,
	operationIDs []string,
) error {
	replayable := false
	for _, operationID := range operationIDs {
		if operationID != "" {
			replayable = true
			break
		}
	}

	runUUIDs := map[string]struct{}{}
	for _, artifactTask := range artifactTasks {
		runUUIDs[artifactTask.RunUUID] = struct{}{}
	}
	if !replayable && len(runUUIDs) < 2 {
		return nil
	}
	return lockRunsInSortedOrder(tx, s.dbDialect, runUUIDs)
}

// lockRunsInSortedOrder row-locks each run in UUID order. Every bulk write
// that locks more than one run goes through here, so they all agree on one
// order.
func lockRunsInSortedOrder(tx *sql.Tx, d dialect.DBDialect, runUUIDs map[string]struct{}) error {
	sortedRunUUIDs := make([]string, 0, len(runUUIDs))
	for runUUID := range runUUIDs {
		sortedRunUUIDs = append(sortedRunUUIDs, runUUID)
	}
	sort.Strings(sortedRunUUIDs)
	for _, runUUID := range sortedRunUUIDs {
		if _, _, err := lockRunRetryGeneration(tx, d, runUUID); err != nil {
			return err
		}
	}
	return nil
}

// lockRunRetryGeneration reads the run's RetryGeneration with a row lock so
// the read observes a retry claim that committed after this transaction's
// snapshot (MySQL REPEATABLE READ).
func lockRunRetryGeneration(tx *sql.Tx, d dialect.DBDialect, runUUID string) (int64, bool, error) {
	q := d.QuoteIdentifier
	query, args, err := d.QueryBuilder().
		Select(q("RetryGeneration")).
		From(q("run_details")).
		Where(sq.Eq{q("UUID"): runUUID}).
		ToSql()
	if err != nil {
		return 0, false, util.NewInternalServerError(err, "Failed to create query to read retry generation of run %s", runUUID)
	}

	var generation sql.NullInt64
	if err := tx.QueryRow(d.SelectForUpdate(query), args...).Scan(&generation); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, false, nil
		}
		return 0, false, util.NewInternalServerError(err, "Failed to read retry generation of run %s", runUUID)
	}
	return generation.Int64, true, nil
}

// CreateArtifactWithTask atomically creates an artifact row and its output link.
// Keeping this transaction inside storage preserves the store-first boundary and
// prevents callers from reaching into the raw DB just to keep `artifacts` and
// `artifact_tasks` in sync for one logical API operation.
func (s *ArtifactStore) CreateArtifactWithTask(
	artifact *model.Artifact,
	artifactTask *model.ArtifactTask,
	operationID string,
) (*model.Artifact, *model.ArtifactTask, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, nil, util.NewInternalServerError(
			err,
			"Failed to start transaction for creating artifact and artifact-task",
		)
	}
	defer func() {
		if rbErr := tx.Rollback(); rbErr != nil &&
			!errors.Is(rbErr, sql.ErrTxDone) {
			glog.Warningf(
				"Failed to rollback artifact create transaction: %v",
				rbErr,
			)
		}
	}()

	artifactTaskCopy := *artifactTask
	if err := artifactTaskCopy.SyncIterationFromProducer(); err != nil {
		return nil, nil, util.NewInternalServerError(
			err,
			"Failed to derive artifact-task iteration: %v",
			err.Error(),
		)
	}
	// Preserve the existing non-idempotent behavior when the caller
	// does not provide an operation ID.
	if operationID == "" {
		newArtifact, newArtifactTask, err :=
			s.createArtifactWithTaskInTransaction(
				tx,
				artifact,
				&artifactTaskCopy,
			)
		if err != nil {
			return nil, nil, util.Wrap(
				err,
				"Failed to create artifact and artifact-task relationship",
			)
		}

		if err := tx.Commit(); err != nil {
			return nil, nil, util.NewInternalServerError(
				err,
				"Failed to commit transaction for creating artifact and artifact-task",
			)
		}

		return newArtifact, newArtifactTask, nil
	}

	identity, err := computeArtifactWriteIdentity(
		artifact.Namespace,
		artifactTaskCopy.RunUUID,
		artifactTaskCopy.TaskID,
		operationID,
	)
	if err != nil {
		return nil, nil, util.NewInternalServerError(
			err,
			"Failed to compute artifact write identity",
		)
	}

	payloadHash, err := computeArtifactWritePayloadHash(
		artifact,
		&artifactTaskCopy,
	)
	if err != nil {
		return nil, nil, util.NewInternalServerError(
			err,
			"Failed to compute artifact write payload hash",
		)
	}

	// Lock the run before the identity row, the same order as bulk writes and
	// retry cleanup, so concurrent single and bulk writes cannot deadlock.
	if _, _, err := lockRunRetryGeneration(tx, s.dbDialect, artifactTaskCopy.RunUUID); err != nil {
		return nil, nil, err
	}

	// Fast path: the operation ID has already been committed.
	existingIdentity, err :=
		s.getArtifactWriteIdentity(tx, identity)
	if err != nil {
		return nil, nil, err
	}

	if existingIdentity != nil {
		return s.getArtifactWriteResult(
			tx,
			existingIdentity,
			&artifactTaskCopy,
			payloadHash,
		)
	}

	// Generate the artifact ID before claiming the durable write identity.
	artifactID, err := s.uuid.NewRandom()
	if err != nil {
		return nil, nil, util.NewInternalServerError(
			err,
			"Failed to create an artifact id",
		)
	}

	writeIdentity := &model.ArtifactWriteIdentity{
		Identity:    identity,
		Namespace:   artifact.Namespace,
		RunUUID:     artifactTaskCopy.RunUUID,
		TaskID:      artifactTaskCopy.TaskID,
		OperationID: operationID,
		PayloadHash: payloadHash,
		ArtifactID:  artifactID.String(),
	}

	// The identity row is the concurrency gate.
	claimedIdentity, err :=
		s.claimArtifactWriteIdentity(
			tx,
			writeIdentity,
		)
	if err != nil {
		return nil, nil, err
	}

	// Someone else committed the same logical operation first.
	if claimedIdentity.ArtifactID != artifactID.String() {
		return s.getArtifactWriteResult(
			tx,
			claimedIdentity,
			&artifactTaskCopy,
			payloadHash,
		)
	}

	// We own the identity, so create the actual artifact/link using
	// the artifact ID recorded in the identity row.
	newArtifact, newArtifactTask, err :=
		s.createArtifactWithTaskInTransactionWithID(
			tx,
			artifact,
			&artifactTaskCopy,
			artifactID.String(),
		)
	if err != nil {
		return nil, nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, nil, util.NewInternalServerError(
			err,
			"Failed to commit transaction for creating artifact and artifact-task",
		)
	}

	return newArtifact, newArtifactTask, nil
}

// CreateArtifactWithTask atomically creates an artifact row and its output link.
// Keeping this transaction inside storage preserves the store-first boundary and
// prevents callers from reaching into the raw DB just to keep `artifacts` and
// `artifact_tasks` in sync for one logical API operation.
func (s *ArtifactStore) createArtifactWithTaskInTransaction(
	tx *sql.Tx,
	artifact *model.Artifact,
	artifactTask *model.ArtifactTask,
) (*model.Artifact, *model.ArtifactTask, error) {
	artifactID, err := s.uuid.NewRandom()
	if err != nil {
		return nil, nil, util.NewInternalServerError(
			err,
			"Failed to create an artifact id",
		)
	}

	return s.createArtifactWithTaskInTransactionWithID(
		tx,
		artifact,
		artifactTask,
		artifactID.String(),
	)
}

func (s *ArtifactStore) createArtifactWithTaskInTransactionWithID(
	tx *sql.Tx,
	artifact *model.Artifact,
	artifactTask *model.ArtifactTask,
	artifactID string,
) (*model.Artifact, *model.ArtifactTask, error) {
	newArtifact, err := s.createArtifactWithExecutorWithID(
		tx.Exec,
		artifact,
		artifactID,
	)
	if err != nil {
		return nil, nil, util.Wrap(err, "Failed to create artifact")
	}

	artifactTaskCopy := *artifactTask
	artifactTaskCopy.ArtifactID = newArtifact.UUID

	newArtifactTask, err :=
		s.createArtifactTaskInTransaction(
			tx,
			&artifactTaskCopy,
		)
	if err != nil {
		return nil, nil, util.Wrap(
			err,
			"Failed to create artifact-task relationship",
		)
	}

	return newArtifact, newArtifactTask, nil
}

func (s *ArtifactStore) claimArtifactWriteIdentity(
	tx *sql.Tx,
	identity *model.ArtifactWriteIdentity,
) (*model.ArtifactWriteIdentity, error) {
	if err := s.createArtifactWriteIdentity(tx, identity); err != nil {
		return nil, err
	}

	claimedIdentity, err :=
		s.getArtifactWriteIdentityForUpdate(
			tx,
			identity.Identity,
		)
	if err != nil {
		return nil, err
	}

	if claimedIdentity == nil {
		return nil, util.NewInternalServerError(
			fmt.Errorf(
				"artifact write identity %q disappeared after claim",
				identity.Identity,
			),
			"Failed to claim artifact write identity",
		)
	}

	return claimedIdentity, nil
}

// CreateArtifactsWithTasks atomically creates a batch of artifacts and output links.
// This method is intentionally all-or-nothing so a later artifact-task failure
// cannot leave earlier artifacts committed without their matching link rows.
func (s *ArtifactStore) CreateArtifactsWithTasks(
	artifacts []*model.Artifact,
	artifactTasks []*model.ArtifactTask,
	operationIDs []string,
) ([]*model.Artifact, []*model.ArtifactTask, error) {
	if len(artifacts) != len(artifactTasks) ||
		len(artifacts) != len(operationIDs) {
		return nil, nil, util.NewInvalidInputError(
			"artifacts, artifact tasks, and operation IDs must have the same length",
		)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, nil, util.NewInternalServerError(err, "Failed to start transaction for bulk artifact creation")
	}
	defer func() {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			glog.Warningf("Failed to rollback bulk artifact create transaction: %v", rbErr)
		}
	}()

	if err := s.lockRunsOfBatch(tx, artifactTasks, operationIDs); err != nil {
		return nil, nil, err
	}

	createdArtifacts := make([]*model.Artifact, 0, len(artifacts))
	createdArtifactTasks := make([]*model.ArtifactTask, 0, len(artifactTasks))
	var pending artifactInsertBatch
	for index, artifact := range artifacts {
		artifactTaskCopy := *artifactTasks[index]
		operationID := operationIDs[index]
		if operationID == "" {
			id, err := s.uuid.NewRandom()
			if err != nil {
				return nil, nil, util.NewInternalServerError(err, "Failed to create an artifact id")
			}
			created, artifactRow, err := s.prepareArtifactRow(artifact, id.String())
			if err != nil {
				return nil, nil, err
			}
			artifactTaskCopy.ArtifactID = created.UUID
			link, linkRow, err := prepareArtifactTaskRow(s.uuid, artifactTaskCopy)
			if err != nil {
				return nil, nil, err
			}
			if err := pending.add(tx, s.dbDialect, artifactRow, linkRow); err != nil {
				return nil, nil, err
			}
			createdArtifacts = append(createdArtifacts, created)
			createdArtifactTasks = append(createdArtifactTasks, link)
			continue
		}

		// Replay lookup and claiming must observe all earlier rows in this batch.
		if err := pending.flush(tx, s.dbDialect); err != nil {
			return nil, nil, err
		}
		if err := artifactTaskCopy.SyncIterationFromProducer(); err != nil {
			return nil, nil, util.Wrap(err, fmt.Sprintf("Failed to sync artifact-task iteration %d", index))
		}

		identity, err := computeArtifactWriteIdentity(
			artifact.Namespace,
			artifactTaskCopy.RunUUID,
			artifactTaskCopy.TaskID,
			operationID,
		)
		if err != nil {
			return nil, nil, util.Wrap(
				err,
				fmt.Sprintf("Failed to compute artifact write identity %d", index),
			)
		}

		payloadHash, err := computeArtifactWritePayloadHash(
			artifact,
			&artifactTaskCopy,
		)
		if err != nil {
			return nil, nil, util.Wrap(
				err,
				fmt.Sprintf("Failed to compute artifact payload hash %d", index),
			)
		}

		existingIdentity, err :=
			s.getArtifactWriteIdentity(tx, identity)
		if err != nil {
			return nil, nil, util.Wrap(
				err,
				fmt.Sprintf(
					"Failed to look up artifact write identity %d",
					index,
				),
			)
		}

		if existingIdentity != nil {
			existingArtifact, existingArtifactTask, err :=
				s.getArtifactWriteResult(
					tx,
					existingIdentity,
					&artifactTaskCopy,
					payloadHash,
				)
			if err != nil {
				return nil, nil, util.Wrap(
					err,
					fmt.Sprintf(
						"Failed to resolve replayed artifact %d",
						index,
					),
				)
			}

			createdArtifacts = append(
				createdArtifacts,
				existingArtifact,
			)
			createdArtifactTasks = append(
				createdArtifactTasks,
				existingArtifactTask,
			)
			continue
		}

		artifactID, err := s.uuid.NewRandom()
		if err != nil {
			return nil, nil, util.Wrap(
				err,
				fmt.Sprintf("Failed to create artifact id %d", index),
			)
		}

		writeIdentity := &model.ArtifactWriteIdentity{
			Identity:    identity,
			Namespace:   artifact.Namespace,
			RunUUID:     artifactTaskCopy.RunUUID,
			TaskID:      artifactTaskCopy.TaskID,
			OperationID: operationID,
			PayloadHash: payloadHash,
			ArtifactID:  artifactID.String(),
		}

		claimedIdentity, err :=
			s.claimArtifactWriteIdentity(
				tx,
				writeIdentity,
			)
		if err != nil {
			return nil, nil, util.Wrap(
				err,
				fmt.Sprintf(
					"Failed to claim artifact write identity %d",
					index,
				),
			)
		}

		if claimedIdentity.ArtifactID != artifactID.String() {
			existingArtifact, existingArtifactTask, err :=
				s.getArtifactWriteResult(
					tx,
					claimedIdentity,
					&artifactTaskCopy,
					payloadHash,
				)
			if err != nil {
				return nil, nil, util.Wrap(
					err,
					fmt.Sprintf(
						"Failed to resolve concurrent replay %d",
						index,
					),
				)
			}

			createdArtifacts = append(
				createdArtifacts,
				existingArtifact,
			)
			createdArtifactTasks = append(
				createdArtifactTasks,
				existingArtifactTask,
			)
			continue
		}

		newArtifact, newArtifactTask, err :=
			s.createArtifactWithTaskInTransactionWithID(
				tx,
				artifact,
				&artifactTaskCopy,
				artifactID.String(),
			)
		if err != nil {
			return nil, nil, util.Wrap(
				err,
				fmt.Sprintf(
					"Failed to create artifact and artifact-task relationship %d",
					index,
				),
			)
		}

		createdArtifacts = append(
			createdArtifacts,
			newArtifact,
		)
		createdArtifactTasks = append(
			createdArtifactTasks,
			newArtifactTask,
		)
	}

	if err := pending.flush(tx, s.dbDialect); err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, util.NewInternalServerError(err, "Failed to commit transaction for bulk artifact creation")
	}
	return createdArtifacts, createdArtifactTasks, nil
}

func matchesLegacyArtifact(artifact, candidate *model.Artifact, identityKey string) bool {
	// GetArtifactsByURI already matched the namespace and URI. Check the
	// remaining scalar fields before serializing the candidate's metadata.
	if candidate.Type != artifact.Type || candidate.Name != artifact.Name || candidate.Description != artifact.Description {
		return false
	}
	candidateKey, err := computeArtifactIdentityKey(candidate)
	return err == nil && candidateKey == identityKey
}

// FindOrCreateArtifactWithTask reuses an artifact that matches the stable reuse identity
// or creates one. IdentityKey uniqueness makes concurrent reimport=false creates share one
// row while unconditional creates leave IdentityKey NULL and may intentionally duplicate.
func (s *ArtifactStore) FindOrCreateArtifactWithTask(artifact *model.Artifact, artifactTask *model.ArtifactTask) (*model.Artifact, *model.ArtifactTask, error) {
	if artifact == nil {
		return nil, nil, util.NewInvalidInputError("artifact is required")
	}
	if artifactTask == nil {
		return nil, nil, util.NewInvalidInputError("artifactTask is required")
	}

	identityKey, err := computeArtifactIdentityKey(artifact)
	if err != nil {
		return nil, nil, util.NewInternalServerError(err, "Failed to compute artifact identity key")
	}

	existingArtifact, err := s.getArtifactByIdentityKey(artifact.Namespace, identityKey)
	if err != nil {
		return nil, nil, err
	}
	if existingArtifact != nil {
		return s.linkExistingArtifact(existingArtifact, artifactTask)
	}

	uri := ""
	if artifact.URI != nil {
		uri = *artifact.URI
	}
	if uri != "" {
		candidates, err := s.GetArtifactsByURI(artifact.Namespace, uri)
		if err != nil {
			return nil, nil, err
		}
		for _, candidate := range candidates {
			if matchesLegacyArtifact(artifact, candidate, identityKey) {
				return s.linkExistingArtifact(candidate, artifactTask)
			}
		}
	}

	artifactToCreate := *artifact
	artifactToCreate.IdentityKey = &identityKey

	tx, err := s.db.Begin()
	if err != nil {
		return nil, nil, util.NewInternalServerError(
			err,
			"Failed to start transaction for finding or creating artifact",
		)
	}
	defer func() {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			glog.Warningf("Failed to rollback artifact find-or-create transaction: %v", rbErr)
		}
	}()

	createdArtifact, createdArtifactTask, err :=
		s.createArtifactWithTaskInTransaction(tx, &artifactToCreate, artifactTask)

	if err == nil {
		if err := tx.Commit(); err != nil {
			return nil, nil, util.NewInternalServerError(
				err,
				"Failed to commit transaction for finding or creating artifact",
			)
		}
		return createdArtifact, createdArtifactTask, nil
	}

	// Another concurrent writer may have inserted the same identity key first.
	_ = tx.Rollback()

	existingArtifact, findErr := s.getArtifactByIdentityKey(artifact.Namespace, identityKey)
	if findErr == nil && existingArtifact != nil {
		return s.linkExistingArtifact(existingArtifact, artifactTask)
	}

	return nil, nil, err
}

// linkExistingArtifact attaches an artifact-task link to an already-persisted artifact.
// Duplicate deliveries for the same logical UniqueLink are treated as success so importer
// retries remain idempotent after TaskStore collapses duplicate task creates.
func (s *ArtifactStore) linkExistingArtifact(existingArtifact *model.Artifact, artifactTask *model.ArtifactTask) (*model.Artifact, *model.ArtifactTask, error) {
	artifactTaskCopy := *artifactTask
	artifactTaskCopy.ArtifactID = existingArtifact.UUID
	if err := artifactTaskCopy.SyncIterationFromProducer(); err != nil {
		return nil, nil, util.NewInternalServerError(err, "Failed to derive artifact-task iteration: %v", err.Error())
	}

	existingLink, err := s.getArtifactTaskByUniqueLink(&artifactTaskCopy)
	if err != nil {
		return nil, nil, err
	}
	if existingLink != nil {
		return existingArtifact, existingLink, nil
	}

	createdLink, err := createArtifactTaskWithExecutor(s.db.Exec, s.uuid, &artifactTaskCopy, s.dbDialect)
	if err == nil {
		return existingArtifact, createdLink, nil
	}

	existingLink, findErr := s.getArtifactTaskByUniqueLink(&artifactTaskCopy)
	if findErr == nil && existingLink != nil {
		return existingArtifact, existingLink, nil
	}
	return nil, nil, err
}

func (s *ArtifactStore) getArtifactWriteIdentity(
	tx *sql.Tx,
	identity string,
) (*model.ArtifactWriteIdentity, error) {
	return s.getArtifactWriteIdentityWithLock(tx, identity, false)
}

func (s *ArtifactStore) getArtifactWriteIdentityForUpdate(
	tx *sql.Tx,
	identity string,
) (*model.ArtifactWriteIdentity, error) {
	return s.getArtifactWriteIdentityWithLock(tx, identity, true)
}

func (s *ArtifactStore) getArtifactWriteIdentityWithLock(
	tx *sql.Tx,
	identity string,
	forUpdate bool,
) (*model.ArtifactWriteIdentity, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()

	query, args, err := qb.
		Select(
			q("Identity"),
			q("Namespace"),
			q("RunUUID"),
			q("TaskID"),
			q("OperationID"),
			q("PayloadHash"),
			q("ArtifactID"),
		).
		From(q("artifact_write_identities")).
		Where(sq.Eq{
			q("Identity"): identity,
		}).
		Limit(1).
		ToSql()
	if err != nil {
		return nil, util.NewInternalServerError(
			err,
			"Failed to create query to get artifact write identity",
		)
	}

	if forUpdate {
		query = s.dbDialect.SelectForUpdate(query)
	}

	var result model.ArtifactWriteIdentity
	err = tx.QueryRow(query, args...).Scan(
		&result.Identity,
		&result.Namespace,
		&result.RunUUID,
		&result.TaskID,
		&result.OperationID,
		&result.PayloadHash,
		&result.ArtifactID,
	)

	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, util.NewInternalServerError(
			err,
			"Failed to get artifact write identity",
		)
	}

	return &result, nil
}

func (s *ArtifactStore) createArtifactWriteIdentityInTransaction(
	tx *sql.Tx,
	identity *model.ArtifactWriteIdentity,
) error {
	q := s.dbDialect.QuoteIdentifier

	statement := s.dbDialect.
		Upsert(
			"artifact_write_identities",
			[]string{"Identity"},
			false,
			[]string{"Identity"},
		).
		Columns(
			q("Identity"),
			q("Namespace"),
			q("RunUUID"),
			q("TaskID"),
			q("OperationID"),
			q("PayloadHash"),
			q("ArtifactID"),
		).
		Values(
			identity.Identity,
			identity.Namespace,
			identity.RunUUID,
			identity.TaskID,
			identity.OperationID,
			identity.PayloadHash,
			identity.ArtifactID,
		)

	query, args, err := statement.ToSql()
	if err != nil {
		return util.NewInternalServerError(
			err,
			"Failed to create query to persist artifact write identity",
		)
	}

	if _, err := tx.Exec(query, args...); err != nil {
		return util.NewInternalServerError(
			err,
			"Failed to create artifact write identity",
		)
	}

	return nil
}

func (s *ArtifactStore) getArtifactTaskByUniqueLinkWithExecutor(
	exec interface {
		Query(string, ...any) (*sql.Rows, error)
	},
	artifactTask *model.ArtifactTask,
) (*model.ArtifactTask, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()

	if artifactTask == nil {
		return nil, nil
	}

	sqlQuery, args, err := qb.
		Select(
			q("UUID"),
			q("ArtifactID"),
			q("TaskID"),
			q("Type"),
			q("Iteration"),
			q("RunUUID"),
			q("Producer"),
			q("ArtifactKey"),
		).
		From(q(artifactTaskTableName)).
		Where(sq.Eq{
			q("ArtifactID"):  artifactTask.ArtifactID,
			q("TaskID"):      artifactTask.TaskID,
			q("Type"):        artifactTask.Type,
			q("Iteration"):   artifactTask.Iteration,
			q("ArtifactKey"): artifactTask.ArtifactKey,
		}).
		Limit(1).
		ToSql()
	if err != nil {
		return nil, util.NewInternalServerError(
			err,
			"Failed to create query to get artifact-task by unique link: %v",
			err.Error(),
		)
	}

	sqlQuery = s.dbDialect.SelectForUpdate(sqlQuery)

	rows, err := exec.Query(sqlQuery, args...)
	if err != nil {
		return nil, util.NewInternalServerError(
			err,
			"Failed to get artifact-task by unique link: %v",
			err.Error(),
		)
	}
	defer rows.Close()

	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, util.NewInternalServerError(err, "Failed to read artifact-task by unique link: %v", err.Error())
		}
		return nil, nil
	}

	var (
		uuid, artifactID, taskID, runUUID, artifactKey string
		ioType                                         int32
		iteration                                      int64
		producerBytes                                  []byte
	)

	if err := rows.Scan(
		&uuid,
		&artifactID,
		&taskID,
		&ioType,
		&iteration,
		&runUUID,
		&producerBytes,
		&artifactKey,
	); err != nil {
		return nil, util.NewInternalServerError(
			err,
			"Failed to scan artifact-task by unique link: %v",
			err.Error(),
		)
	}

	var producer model.JSONData
	if producerBytes != nil {
		if err := producer.Scan(producerBytes); err != nil {
			return nil, util.NewInternalServerError(
				err,
				"Failed to parse artifact-task producer: %v",
				err.Error(),
			)
		}
	}

	return &model.ArtifactTask{
		UUID:        uuid,
		ArtifactID:  artifactID,
		TaskID:      taskID,
		Type:        model.IOType(ioType),
		Iteration:   iteration,
		RunUUID:     runUUID,
		Producer:    producer,
		ArtifactKey: artifactKey,
	}, nil
}

func (s *ArtifactStore) getArtifactTaskByUniqueLink(artifactTask *model.ArtifactTask) (*model.ArtifactTask, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	if artifactTask == nil {
		return nil, nil
	}
	sql, args, err := qb.
		Select(
			q("UUID"),
			q("ArtifactID"),
			q("TaskID"),
			q("Type"),
			q("Iteration"),
			q("RunUUID"),
			q("Producer"),
			q("ArtifactKey"),
		).
		From(q(artifactTaskTableName)).
		Where(sq.Eq{
			q("ArtifactID"):  artifactTask.ArtifactID,
			q("TaskID"):      artifactTask.TaskID,
			q("Type"):        artifactTask.Type,
			q("Iteration"):   artifactTask.Iteration,
			q("ArtifactKey"): artifactTask.ArtifactKey,
		}).
		Limit(1).
		ToSql()
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to create query to get artifact-task by unique link: %v", err.Error())
	}
	rows, err := s.db.Query(sql, args...)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to get artifact-task by unique link: %v", err.Error())
	}
	defer rows.Close()

	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, util.NewInternalServerError(err, "Failed to iterate artifact-task by unique link: %v", err.Error())
		}
		return nil, nil
	}
	var (
		uuid, artifactID, taskID, runUUID, artifactKey string
		ioType                                         int32
		iteration                                      int64
		producerBytes                                  []byte
	)
	if err := rows.Scan(&uuid, &artifactID, &taskID, &ioType, &iteration, &runUUID, &producerBytes, &artifactKey); err != nil {
		return nil, util.NewInternalServerError(err, "Failed to scan artifact-task by unique link: %v", err.Error())
	}
	var producer model.JSONData
	if producerBytes != nil {
		if err := producer.Scan(producerBytes); err != nil {
			return nil, util.NewInternalServerError(err, "Failed to parse artifact-task producer: %v", err.Error())
		}
	}
	return &model.ArtifactTask{
		UUID:        uuid,
		ArtifactID:  artifactID,
		TaskID:      taskID,
		Type:        model.IOType(ioType),
		Iteration:   iteration,
		RunUUID:     runUUID,
		Producer:    producer,
		ArtifactKey: artifactKey,
	}, nil
}

func computeArtifactIdentityKey(artifact *model.Artifact) (string, error) {
	if artifact == nil {
		return "", fmt.Errorf("artifact is nil")
	}
	uri := ""
	if artifact.URI != nil {
		uri = *artifact.URI
	}

	var identity bytes.Buffer
	if err := binary.Write(&identity, binary.BigEndian, int32(artifact.Type)); err != nil {
		return "", err
	}
	for _, value := range []string{uri, artifact.Name, artifact.Description} {
		if err := writeLengthPrefixedString(&identity, value); err != nil {
			return "", err
		}
	}
	metadataBytes, err := canonicalArtifactMetadataBytes(artifact.Metadata)
	if err != nil {
		return "", err
	}
	if err := writeLengthPrefixedString(&identity, string(metadataBytes)); err != nil {
		return "", err
	}
	digest := sha256.Sum256(identity.Bytes())
	return hex.EncodeToString(digest[:]), nil
}

func canonicalArtifactMetadataBytes(metadata model.JSONData) ([]byte, error) {
	if metadata == nil {
		return []byte("{}"), nil
	}
	keys := make([]string, 0, len(metadata))
	for key := range metadata {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	ordered := make(map[string]interface{}, len(metadata))
	for _, key := range keys {
		ordered[key] = metadata[key]
	}
	return json.Marshal(ordered)
}

func (s *ArtifactStore) getArtifactWithExecutor(
	exec interface {
		Query(string, ...any) (*sql.Rows, error)
	},
	artifactID string,
) (*model.Artifact, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()

	query, args, err := qb.
		Select(dialect.QuoteAll(q, artifactColumns)...).
		From(q(artifactTableName)).
		Where(sq.Eq{
			q("UUID"): artifactID,
		}).
		Limit(1).
		ToSql()
	if err != nil {
		return nil, util.NewInternalServerError(
			err,
			"Failed to create query to get artifact: %v",
			err.Error(),
		)
	}

	// A shared lock reads the latest committed row without waiting on the
	// foreign-key lock that a concurrent input link holds on the artifact.
	// An exclusive lock here deadlocks with that link while this replay
	// holds the run lock and the link waits for it.
	query = s.dbDialect.SelectForShare(query)

	rows, err := exec.Query(query, args...)
	if err != nil {
		return nil, util.NewInternalServerError(
			err,
			"Failed to get artifact: %v",
			err.Error(),
		)
	}
	defer rows.Close()

	artifacts, err := s.scanRows(rows)
	if err != nil {
		return nil, util.NewInternalServerError(
			err,
			"Failed to scan artifact: %v",
			err.Error(),
		)
	}
	if len(artifacts) == 0 {
		return nil, nil
	}

	return artifacts[0], nil
}

func (s *ArtifactStore) getArtifactByIdentityKey(namespace, identityKey string) (*model.Artifact, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	if identityKey == "" {
		return nil, nil
	}
	sql, args, err := qb.
		Select(dialect.QuoteAll(q, artifactColumns)...).
		From(q(artifactTableName)).
		Where(sq.Eq{
			q("Namespace"):   namespace,
			q("IdentityKey"): identityKey,
		}).
		Limit(1).
		ToSql()
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to create query to get artifact by identity key: %v", err.Error())
	}
	rows, err := s.db.Query(sql, args...)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to get artifact by identity key: %v", err.Error())
	}
	defer rows.Close()
	artifacts, err := s.scanRows(rows)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to scan artifact by identity key: %v", err.Error())
	}
	if len(artifacts) == 0 {
		return nil, nil
	}
	return artifacts[0], nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanArtifactRow(scanner rowScanner) (*model.Artifact, error) {
	var uuid, namespace string
	var name, uri, uriHash, description, identityKey sql.NullString
	var artifactType sql.NullInt32
	var createdAtInSec, lastUpdateInSec int64
	var metadataBytes []byte
	var numberValue sql.NullFloat64

	err := scanner.Scan(
		&uuid,
		&namespace,
		&artifactType,
		&uri,
		&uriHash,
		&name,
		&description,
		&createdAtInSec,
		&lastUpdateInSec,
		&metadataBytes,
		&numberValue,
		&identityKey,
	)
	if err != nil {
		return nil, err
	}

	// Parse metadata JSON
	var metadata model.JSONData
	if metadataBytes != nil {
		err = metadata.Scan(metadataBytes)
		if err != nil {
			return nil, util.NewInternalServerError(err, "Failed to parse artifact metadata")
		}
	}

	artifact := &model.Artifact{
		UUID:            uuid,
		Namespace:       namespace,
		Type:            model.ArtifactType(artifactType.Int32),
		URIHash:         uriHash.String,
		Name:            name.String,
		Description:     description.String,
		CreatedAtInSec:  createdAtInSec,
		LastUpdateInSec: lastUpdateInSec,
		Metadata:        metadata,
	}
	if numberValue.Valid {
		artifact.NumberValue = &numberValue.Float64
	}
	if identityKey.Valid {
		artifact.IdentityKey = &identityKey.String
	}

	if uri.Valid {
		artifact.URI = &uri.String
	}
	return artifact, nil
}

func (s *ArtifactStore) scanRows(rows *sql.Rows) ([]*model.Artifact, error) {
	var artifacts []*model.Artifact
	for rows.Next() {
		artifact, err := scanArtifactRow(rows)
		if err != nil {
			return nil, err
		}
		artifacts = append(artifacts, artifact)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return artifacts, nil
}

func (s *ArtifactStore) ListArtifacts(filterContext *model.FilterContext, opts *list.Options) ([]*model.Artifact, int, string, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	errorF := func(err error) ([]*model.Artifact, int, string, error) {
		return nil, 0, "", util.NewInternalServerError(err, "Failed to list artifacts: %v", err)
	}

	// SQL for getting the filtered and paginated rows
	sqlBuilder := qb.Select(dialect.QuoteAll(q, artifactColumns)...).From(q(artifactTableName))

	// Apply namespace filtering if provided
	if filterContext != nil && filterContext.ReferenceKey != nil {
		if filterContext.Type == model.NamespaceResourceType {
			sqlBuilder = sqlBuilder.Where(sq.Eq{q("Namespace"): filterContext.ID})
		} else {
			return nil, 0, "", util.NewInvalidInputError("Unsupported artifact filter type %q", filterContext.Type)
		}
	}

	sqlBuilder = opts.AddFilterToSelect(sqlBuilder, q)

	rowsSQL, rowsArgs, err := opts.AddPaginationToSelect(sqlBuilder, q, s.dbDialect.StringCollation()).ToSql()
	if err != nil {
		return errorF(err)
	}

	// SQL for getting total size
	countBuilder := qb.Select("count(*)").From(q(artifactTableName))
	if filterContext != nil && filterContext.ReferenceKey != nil {
		if filterContext.Type == model.NamespaceResourceType {
			countBuilder = countBuilder.Where(sq.Eq{q("Namespace"): filterContext.ID})
		} else {
			return nil, 0, "", util.NewInvalidInputError("Unsupported artifact filter type %q", filterContext.Type)
		}
	}
	sizeSQL, sizeArgs, err := opts.AddFilterToSelect(countBuilder, q).ToSql()
	if err != nil {
		return errorF(err)
	}

	// Use a transaction to make sure we're returning the totalSize of the same rows queried
	tx, err := s.db.Begin()
	if err != nil {
		return errorF(err)
	}
	rollback := func() {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			glog.Warningf("Failed to rollback artifact list transaction: %v", rbErr)
		}
	}

	rows, err := tx.Query(rowsSQL, rowsArgs...)
	if err != nil {
		rollback()
		return errorF(err)
	}
	if err := rows.Err(); err != nil {
		rollback()
		return errorF(err)
	}
	artifacts, err := s.scanRows(rows)
	if err != nil {
		rollback()
		return errorF(err)
	}
	defer rows.Close()

	sizeRow, err := tx.Query(sizeSQL, sizeArgs...)
	if err != nil {
		rollback()
		return errorF(err)
	}
	if err := sizeRow.Err(); err != nil {
		rollback()
		return errorF(err)
	}
	totalSize, err := list.ScanRowToTotalSize(sizeRow)
	if err != nil {
		rollback()
		return errorF(err)
	}
	defer sizeRow.Close()

	err = tx.Commit()
	if err != nil {
		return errorF(err)
	}

	if len(artifacts) <= opts.PageSize {
		return artifacts, totalSize, "", nil
	}

	npt, err := opts.NextPageToken(artifacts[opts.PageSize])
	if err != nil {
		return errorF(err)
	}
	return artifacts[:opts.PageSize], totalSize, npt, nil
}

func (s *ArtifactStore) GetArtifact(id string) (*model.Artifact, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	sql, args, err := qb.
		Select(dialect.QuoteAll(q, artifactColumns)...).
		From(q(artifactTableName)).
		Where(sq.Eq{q("UUID"): id}).
		Limit(1).ToSql()
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to create query to get artifact: %v", err.Error())
	}

	r, err := s.db.Query(sql, args...)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to get artifact: %v", err.Error())
	}
	defer r.Close()

	artifacts, err := s.scanRows(r)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to get artifact: %v", err.Error())
	}
	if len(artifacts) > 1 {
		return nil, util.NewInternalServerError(errors.New("multiple artifacts found"), "Failed to get artifact %s: multiple rows returned", id)
	}
	if len(artifacts) == 0 {
		return nil, util.NewResourceNotFoundError("artifact", fmt.Sprint(id))
	}

	return artifacts[0], nil
}

// maxIDsPerQuery defines the maximum number of ID terms in a single compound SELECT query.
// SQLite enforces a default SQLITE_LIMIT_COMPOUND_SELECT of 500 terms. Chunking larger
// requests into bounded batches of at most 500 terms prevents "too many terms in compound SELECT"
// while keeping database-side comparison semantics intact across all dialects.
const maxIDsPerQuery = 500

func ownershipBatchSize(d dialect.DBDialect) int {
	// MySQL and MariaDB open a table instance per UNION ALL branch.
	// Limit concurrent table handles without changing UUID comparisons.
	if d.Name() == "mysql" {
		return 100
	}
	return maxIDsPerQuery
}

// GetArtifactsByIDs returns ownership summaries (UUID, namespace and name) keyed by requested ID.
// Each request is compared directly with the UUID column. A request index
// preserves its exact spelling independently of database collation rules.
// Requests with many distinct IDs are partitioned into bounded
// batches to stay within compound SELECT limits (such as SQLite's SQLITE_LIMIT_COMPOUND_SELECT).
func (s *ArtifactStore) GetArtifactsByIDs(artifactIDs []string) (map[string]*model.Artifact, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	artifactsByID := make(map[string]*model.Artifact)
	if len(artifactIDs) == 0 {
		return artifactsByID, nil
	}

	dedupedIDs := make([]string, 0, len(artifactIDs))
	seenIDs := make(map[string]struct{}, len(artifactIDs))
	for _, id := range artifactIDs {
		if id == "" {
			continue
		}
		if _, seen := seenIDs[id]; seen {
			continue
		}
		seenIDs[id] = struct{}{}
		dedupedIDs = append(dedupedIDs, id)
	}
	if len(dedupedIDs) == 0 {
		return artifactsByID, nil
	}

	artifactColumn := dialect.QualifiedColumn(q, artifactTableName)
	batchSize := ownershipBatchSize(s.dbDialect)
	selectCols := []string{artifactColumn("UUID"), artifactColumn("Namespace"), artifactColumn("Name")}

	for i := 0; i < len(dedupedIDs); i += batchSize {
		end := i + batchSize
		if end > len(dedupedIDs) {
			end = len(dedupedIDs)
		}
		chunk := dedupedIDs[i:end]

		// Direct column comparisons retain each database's point-lookup
		// collation semantics, including MariaDB PAD SPACE collations.
		queryBuilder := qb.Select().
			Column("0 AS " + q("req_id")).
			Columns(selectCols...).
			From(q(artifactTableName)).
			Where(sq.Eq{q("UUID"): chunk[0]})
		for index, id := range chunk[1:] {
			part, args, buildErr := qb.Select().
				Column(strconv.Itoa(index+1) + " AS " + q("req_id")).
				Columns(selectCols...).
				From(q(artifactTableName)).
				Where(sq.Eq{q("UUID"): id}).
				PlaceholderFormat(sq.Question).ToSql()
			if buildErr != nil {
				return nil, util.NewInternalServerError(buildErr, "Failed to build ownership lookup")
			}
			queryBuilder = queryBuilder.Suffix("UNION ALL "+part, args...)
		}

		var sqlStr string
		var sqlArgs []interface{}
		var err error
		if s.dbDialect != nil {
			sqlStr, sqlArgs, err = s.dbDialect.FinalizeSelect(queryBuilder)
		} else {
			sqlStr, sqlArgs, err = queryBuilder.ToSql()
		}
		if err != nil {
			return nil, util.NewInternalServerError(err, "Failed to create query to get artifacts by IDs: %v", err.Error())
		}

		r, err := s.db.Query(sqlStr, sqlArgs...)
		if err != nil {
			return nil, util.NewInternalServerError(err, "Failed to get artifacts by IDs: %v", err.Error())
		}

		for r.Next() {
			var requestIndex int
			var name sql.NullString
			artifact := &model.Artifact{}
			if err := r.Scan(&requestIndex, &artifact.UUID, &artifact.Namespace, &name); err != nil {
				r.Close()
				return nil, util.NewInternalServerError(err, "Failed to scan artifacts by IDs: %v", err.Error())
			}
			artifact.Name = name.String
			artifactsByID[chunk[requestIndex]] = artifact
		}
		if err := r.Err(); err != nil {
			r.Close()
			return nil, util.NewInternalServerError(err, "Failed to iterate artifacts by IDs: %v", err.Error())
		}
		r.Close()
	}

	return artifactsByID, nil
}

// GetArtifactsByURI returns artifacts matching Namespace and URI exactly.
// Unlike ListArtifacts, this path issues a single equality query and does not
// run a COUNT(*) or pagination loop. Lookups use the indexed (Namespace,
// URIHash) columns. Exact URI equality is re-checked in Go to protect against
// hash collisions. URIHash is populated on every write; migration backfill
// covers any pre-existing rows, so empty-hash fallbacks are intentionally
// omitted.
//
// An empty namespace is valid and required in single-user mode, where
// ReplaceNamespace clears namespaces before persistence. Multi-user callers
// must still supply a non-empty namespace at the API authorization layer.
func (s *ArtifactStore) GetArtifactsByURI(namespace, uri string) ([]*model.Artifact, error) {
	q := s.dbDialect.QuoteIdentifier
	qb := s.dbDialect.QueryBuilder()
	if uri == "" {
		return nil, util.NewInvalidInputError("uri is required for GetArtifactsByURI")
	}

	uriHash := artifactURIHash(uri)
	sql, args, err := qb.
		Select(dialect.QuoteAll(q, artifactColumns)...).
		From(q(artifactTableName)).
		Where(sq.Eq{
			q("Namespace"): namespace,
			q("URIHash"):   uriHash,
		}).
		ToSql()
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to create query to get artifacts by URI: %v", err.Error())
	}

	rows, err := s.db.Query(sql, args...)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to get artifacts by URI: %v", err.Error())
	}
	defer rows.Close()

	artifacts, err := s.scanRows(rows)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to scan artifacts by URI: %v", err.Error())
	}

	// Protect against rare SHA-256 collisions by requiring exact URI equality.
	matched := make([]*model.Artifact, 0, len(artifacts))
	for _, artifact := range artifacts {
		if artifact.URI != nil && *artifact.URI == uri {
			matched = append(matched, artifact)
		}
	}
	return matched, nil
}
