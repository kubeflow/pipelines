// Copyright 2026 The Kubeflow Authors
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

package storage

import (
	"database/sql"
	"fmt"
	"sort"

	sq "github.com/Masterminds/squirrel"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/common/util"
)

const (
	pipelineSharedNamespacesTable = "pipeline_shared_namespaces"
)

// insertSharedNamespacesInTx stores the consumer namespaces of a pipeline in a
// single batch INSERT. The caller owns the transaction and its rollback.
func insertSharedNamespacesInTx(tx *sql.Tx, dbDialect dialect.DBDialect, pipelineID string, namespaces []string) error {
	if len(namespaces) == 0 {
		return nil
	}
	q := dbDialect.QuoteIdentifier
	builder := dbDialect.QueryBuilder().Insert(q(pipelineSharedNamespacesTable)).Columns(q("PipelineId"), q("Namespace"))
	for _, namespace := range namespaces {
		builder = builder.Values(pipelineID, namespace)
	}
	insertSQL, args, err := builder.ToSql()
	if err != nil {
		return util.NewInternalServerError(err, "Failed to create query to share pipeline %v", pipelineID)
	}
	if _, err := tx.Exec(insertSQL, args...); err != nil {
		return util.NewInternalServerError(err, "Failed to share pipeline %v", pipelineID)
	}
	return nil
}

// querySharedNamespacesForPipelines returns pipeline ID -> sorted consumer
// namespaces. Pipelines without consumers are absent from the map.
func querySharedNamespacesForPipelines(querier sqlQuerier, dbDialect dialect.DBDialect, pipelineIDs []string) (map[string][]string, error) {
	result := make(map[string][]string)
	if len(pipelineIDs) == 0 {
		return result, nil
	}
	q := dbDialect.QuoteIdentifier
	selectSQL, args, err := dbDialect.QueryBuilder().
		Select(q("PipelineId"), q("Namespace")).
		From(q(pipelineSharedNamespacesTable)).
		Where(sq.Eq{q("PipelineId"): pipelineIDs}).
		ToSql()
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to create query to get pipeline consumer namespaces")
	}
	rows, err := querier.Query(selectSQL, args...)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to get pipeline consumer namespaces")
	}
	defer rows.Close()
	for rows.Next() {
		var pipelineID, namespace string
		if err := rows.Scan(&pipelineID, &namespace); err != nil {
			return nil, util.NewInternalServerError(err, "Failed to scan pipeline consumer namespace row")
		}
		result[pipelineID] = append(result[pipelineID], namespace)
	}
	if err := rows.Err(); err != nil {
		return nil, util.NewInternalServerError(err, "Failed to read pipeline consumer namespaces")
	}
	for _, namespaces := range result {
		sort.Strings(namespaces)
	}
	return result, nil
}

// sharedWithNamespacePredicate matches pipelines whose consumer list contains
// namespace. Its subquery uses '?' placeholders and is wrapped in sq.Expr so the
// outer query numbers PostgreSQL placeholders sequentially.
func sharedWithNamespacePredicate(dbDialect dialect.DBDialect, namespace string) (sq.Sqlizer, error) {
	q := dbDialect.QuoteIdentifier
	subSQL, subArgs, err := dbDialect.QueryBuilder().
		Select(q("PipelineId")).
		From(q(pipelineSharedNamespacesTable)).
		Where(sq.Eq{q("Namespace"): namespace}).
		PlaceholderFormat(sq.Question).
		ToSql()
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to build the shared-pipeline subquery for namespace %q", namespace)
	}
	return sq.Expr(fmt.Sprintf("%s.%s IN (%s)", q("pipelines"), q("UUID"), subSQL), subArgs...), nil
}

// GetPipelineSharedNamespaces returns the sorted consumer namespaces of a
// pipeline, or nil when it is not shared.
func (s *PipelineStore) GetPipelineSharedNamespaces(pipelineID string) ([]string, error) {
	shares, err := querySharedNamespacesForPipelines(s.db, s.dbDialect, []string{pipelineID})
	if err != nil {
		return nil, err
	}
	return shares[pipelineID], nil
}

// lockPipeline serializes updates and deletes even when no grant rows exist.
// SQLite's SelectForUpdate is a no-op and relies on its database-wide write lock.
func (s *PipelineStore) lockPipeline(tx *sql.Tx, id string) (string, error) {
	q := s.dbDialect.QuoteIdentifier
	query, args, err := s.dbDialect.QueryBuilder().Select(q("Namespace")).From(q("pipelines")).Where(sq.Eq{q("UUID"): id}).ToSql()
	if err != nil {
		return "", util.NewInternalServerError(err, "Failed to build pipeline lock query")
	}
	var owner sql.NullString
	err = tx.QueryRow(s.dbDialect.SelectForUpdate(query), args...).Scan(&owner)
	if err == sql.ErrNoRows {
		return "", util.NewResourceNotFoundError("Pipeline", id)
	}
	if err != nil {
		return "", util.NewInternalServerError(err, "Failed to lock pipeline %s", id)
	}
	return owner.String, nil
}

func (s *PipelineStore) replaceGrants(tx *sql.Tx, id string, namespaces []string) error {
	q := s.dbDialect.QuoteIdentifier
	query, args, err := s.dbDialect.QueryBuilder().Delete(q(pipelineSharedNamespacesTable)).Where(sq.Eq{q("PipelineId"): id}).ToSql()
	if err != nil {
		return util.NewInternalServerError(err, "Failed to build grant deletion query")
	}
	if _, err := tx.Exec(query, args...); err != nil {
		return util.NewInternalServerError(err, "Failed to unshare pipeline %s", id)
	}
	return insertSharedNamespacesInTx(tx, s.dbDialect, id, namespaces)
}
