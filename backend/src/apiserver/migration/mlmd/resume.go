// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package mlmd

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"sort"
	"strings"

	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"gorm.io/gorm"
)

// A record can map to several rows, as with a split metrics artifact.
type migrationRow struct {
	values []any
}

type migrationStream struct {
	table   string
	columns []string
	json    map[string]bool
	records [][]migrationRow
}

const (
	migrationBatchRows  = 100
	migrationBatchBytes = 1 << 20
	// A split artifact may exceed the ordinary batch target to keep its rows
	// atomic, but it must fit this estimated-byte ceiling.
	maxArtifactTransactionBytes = 16 << 20
)

func (row migrationRow) estimatedBytes() uint64 {
	size := uint64(256)
	for _, value := range row.values {
		switch value := value.(type) {
		case string:
			size += 2 * uint64(len(value))
		case *string:
			if value != nil {
				size += 2 * uint64(len(*value))
			}
		default:
			size += 32
		}
	}
	return size
}

func estimatedRecordBytes(record []migrationRow) uint64 {
	var bytes uint64
	for _, row := range record {
		bytes += row.estimatedBytes()
	}
	return bytes
}

// Limit the size of an individual SQL statement. A single legacy row can
// exceed the soft byte limit and is sent alone. A split artifact still commits
// atomically even if it needs several statements.
func migrationStatementSize(rows []migrationRow, sqlBytesPerRow int) int {
	var bytes uint64
	for i, row := range rows[:min(len(rows), migrationBatchRows)] {
		bytes += row.estimatedBytes() + uint64(sqlBytesPerRow)
		if bytes > migrationBatchBytes {
			return max(1, i)
		}
	}
	return min(len(rows), migrationBatchRows)
}

// Size a transaction by destination work while keeping each source record atomic.
func migrationTransactionSize(records [][]migrationRow) (int, uint64) {
	var rows int
	var bytes uint64
	for i, record := range records {
		if i > 0 && len(record) > migrationBatchRows-rows {
			return i, bytes
		}
		recordBytes := estimatedRecordBytes(record)
		if i > 0 && recordBytes > migrationBatchBytes-bytes {
			return i, bytes
		}
		rows += len(record)
		bytes += recordBytes
		if rows >= migrationBatchRows || bytes >= migrationBatchBytes {
			// A single oversized record consumes the entire transaction.
			return i + 1, bytes
		}
	}
	return len(records), bytes
}

func migrationRows(records [][]migrationRow) []migrationRow {
	var rows []migrationRow
	for _, record := range records {
		rows = append(rows, record...)
	}
	return rows
}

func (stream migrationStream) sync(ctx context.Context, db *gorm.DB, dialect migrationDialect, sourceByUUID map[string]string, verifyOnly bool) error {
	table := "`" + stream.table + "`"
	var mismatchFields, placeholders, jsonMismatches []string
	var checkColumns, jsonColumns []int
	for index, name := range stream.columns {
		column := "`" + name + "`"
		predicate, placeholder := "BINARY "+column+" <=> BINARY ?", "?"
		switch {
		case stream.json[name] && dialect == mariaDBMigration:
			// An empty string cannot represent a JSON document.
			jsonMismatches = append(jsonMismatches, "IF("+predicate+", NULL, BINARY COALESCE("+column+", ''))")
			jsonColumns = append(jsonColumns, index)
			placeholders = append(placeholders, placeholder)
			continue
		case stream.json[name]:
			placeholder = "CAST(? AS JSON)"
			predicate = column + " <=> " + placeholder
		case name == "Fingerprint":
			// Cache backfill owns this field and preserves pre-existing native keys.
			predicate = "(? IS NULL OR " + column + " IS NOT NULL)"
		}
		placeholders = append(placeholders, placeholder)
		checkColumns = append(checkColumns, index)
		mismatchFields = append(mismatchFields, "IF("+predicate+", NULL, '"+name+"')")
	}
	checkColumns = append(checkColumns, jsonColumns...)
	// Each branch probes one UUID. MariaDB returns JSON only for byte mismatches.
	checkSQL := "SELECT UUID, CONCAT_WS(', ', " + strings.Join(mismatchFields, ", ") + ")"
	if len(jsonMismatches) != 0 {
		checkSQL += ", " + strings.Join(jsonMismatches, ", ")
	}
	checkSQL += " FROM " + table + " WHERE UUID=?"
	insertSQL := "INSERT IGNORE INTO " + table + " (" + strings.Join(stream.columns, ",") + ") VALUES "
	valueSQL := "(" + strings.Join(placeholders, ",") + ")"
	db = db.WithContext(ctx)

	check := func(tx *gorm.DB, expected []migrationRow) ([]migrationRow, error) {
		var missing []migrationRow
		for len(expected) > 0 {
			n := migrationStatementSize(expected, len(checkSQL)+len(" UNION ALL "))
			batch := expected[:n]
			args := make([]any, 0, n*(len(checkColumns)+1))
			expectedByID := make(map[string][]any, n)
			for _, row := range batch {
				for _, column := range checkColumns {
					args = append(args, row.values[column])
				}
				id := row.values[0].(string)
				args = append(args, id)
				expectedByID[id] = row.values
			}
			query := checkSQL + strings.Repeat(" UNION ALL "+checkSQL, n-1)
			rows, err := tx.Raw(query, args...).Rows()
			if err != nil {
				return nil, err
			}
			var id, fields string
			documents := make([]sql.NullString, len(jsonColumns))
			destinations := make([]any, 2, 2+len(jsonColumns))
			destinations[0], destinations[1] = &id, &fields
			for index := range documents {
				destinations = append(destinations, &documents[index])
			}
			for rows.Next() {
				if err := rows.Scan(destinations...); err != nil {
					rows.Close()
					return nil, err
				}
				if values, found := expectedByID[id]; found {
					for offset, column := range jsonColumns {
						if !documents[offset].Valid {
							continue
						}
						expected, hasExpected := values[column].(string)
						if !hasExpected || !equalMigrationJSON(documents[offset].String, expected) {
							if fields != "" {
								fields += ", "
							}
							fields += stream.columns[column]
						}
					}
				}
				if fields != "" {
					rows.Close()
					return nil, fmt.Errorf("%s UUID %s for %s has conflicting migrated fields: %s", stream.table, id, sourceByUUID[id], fields)
				}
				delete(expectedByID, id)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return nil, err
			}
			for _, row := range batch {
				if _, missingRow := expectedByID[row.values[0].(string)]; missingRow {
					missing = append(missing, row)
				}
			}
			expected = expected[n:]
		}
		return missing, nil
	}

	start := len(stream.records)
	if !verifyOnly {
		var probeErr error
		start = sort.Search(len(stream.records), func(index int) bool {
			if probeErr != nil {
				return true
			}
			missing, err := check(db, stream.records[index])
			probeErr = err
			return err != nil || len(missing) != 0
		})
		if probeErr != nil {
			return probeErr
		}
	}

	// Binary search is a hint. Verify the presumed prefix to detect a hole
	// or conflicting fields after a restore. Cleanup checks the entire stream.
	offset := 0
	for batch := range slices.Chunk(stream.records[:start], 100) {
		missing, err := check(db, migrationRows(batch))
		if err != nil {
			return err
		}
		if len(missing) != 0 {
			if verifyOnly {
				id := missing[0].values[0].(string)
				return fmt.Errorf("%s UUID %s for %s is missing during cleanup validation", stream.table, id, sourceByUUID[id])
			}
			start = offset
			break
		}
		offset += len(batch)
	}

	for start < len(stream.records) {
		recordCount, estimatedBytes := migrationTransactionSize(stream.records[start:])
		expected := migrationRows(stream.records[start : start+recordCount])
		start += recordCount
		missing, err := check(db, expected)
		if err != nil {
			return err
		}
		if len(missing) == 0 {
			continue
		}
		if len(expected) > migrationBatchRows || estimatedBytes > migrationBatchBytes {
			id := expected[0].values[0].(string)
			log.Printf("MLMD migration: isolated oversized record table=%s source=%q destination_rows=%d estimated_bytes=%d",
				stream.table, sourceByUUID[id], len(expected), estimatedBytes)
		}
		if err := db.Transaction(func(tx *gorm.DB) error {
			for len(missing) > 0 {
				n := migrationStatementSize(missing, len(valueSQL)+1)
				args := make([]any, 0, n*len(stream.columns))
				for _, row := range missing[:n] {
					args = append(args, row.values...)
				}
				if err := tx.Exec(insertSQL+valueSQL+strings.Repeat(","+valueSQL, n-1), args...).Error; err != nil {
					return err
				}
				if err := rejectInsertWarnings(tx); err != nil {
					return err
				}
				missing = missing[n:]
			}
			unwritten, err := check(tx, expected)
			if err != nil {
				return err
			}
			if len(unwritten) > 0 {
				id := unwritten[0].values[0].(string)
				return fmt.Errorf("%s UUID %s for %s is missing after inserting", stream.table, id, sourceByUUID[id])
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func encodeMigrationJSON(values ...any) ([]string, error) {
	encoded := make([]string, len(values))
	for i, value := range values {
		data, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		encoded[i] = string(data)
	}
	return encoded, nil
}

// Keep the fields inspected during source-backed validation and cleanup aligned.
var (
	taskMigrationColumns     = strings.Split("UUID,Namespace,RunUUID,pods,CreatedAtInSec,StartedInSec,FinishedInSec,Fingerprint,CachedTaskUUID,Name,DisplayName,State,StateHistory,InputParameters,OutputParameters,Type,TypeAttrs,StatusMetadata", ",")
	taskMigrationJSON        = map[string]bool{"pods": true, "StateHistory": true, "InputParameters": true, "OutputParameters": true, "TypeAttrs": true, "StatusMetadata": true}
	artifactMigrationColumns = strings.Split("UUID,Namespace,Type,URI,URIHash,Name,Description,CreatedAtInSec,LastUpdateInSec,Metadata,NumberValue", ",")
	artifactMigrationJSON    = map[string]bool{"Metadata": true}
	linkMigrationColumns     = strings.Split("UUID,ArtifactID,TaskID,Type,Iteration,RunUUID,Producer,ArtifactKey", ",")
	linkMigrationJSON        = map[string]bool{"Producer": true}
)

func (dialect migrationDialect) syncTasks(ctx context.Context, db *gorm.DB, table string, plan Plan, verifyOnly bool) error {
	stream := migrationStream{table: table,
		columns: taskMigrationColumns,
		json:    taskMigrationJSON,
	}
	for _, task := range plan.Tasks {
		pods, attrs := task.Pods, task.TypeAttrs
		if pods == nil {
			pods = model.JSONSlice{}
		}
		if attrs == nil {
			attrs = model.JSONData{}
		}
		values, err := encodeMigrationJSON(pods, task.StateHistory, task.InputParameters, task.OutputParameters, attrs, task.StatusMetadata)
		if err != nil {
			return err
		}
		stream.records = append(stream.records, []migrationRow{{[]any{
			task.UUID, task.Namespace, task.RunUUID, values[0], task.CreatedAtInSec, task.StartedInSec,
			task.FinishedInSec, "", task.CachedTaskUUID, task.Name, task.DisplayName, int32(task.State),
			values[1], values[2], values[3], int32(task.Type), values[4], values[5],
		}}})
	}
	return stream.sync(ctx, db, dialect, plan.sourceByUUID, verifyOnly)
}

func artifactMigrationStream() migrationStream {
	return migrationStream{table: "artifacts",
		columns: artifactMigrationColumns,
		json:    artifactMigrationJSON,
	}
}

func artifactMigrationRecord(artifacts []model.Artifact) ([]migrationRow, error) {
	// The metrics transform copies a single metadata map to every split row.
	metadata, err := encodeMigrationJSON(artifacts[0].Metadata)
	if err != nil {
		return nil, err
	}
	record := make([]migrationRow, 0, len(artifacts))
	for _, artifact := range artifacts {
		record = append(record, migrationRow{[]any{artifact.UUID, artifact.Namespace, int32(artifact.Type), artifact.URI,
			artifact.URIHash, artifact.Name, artifact.Description, artifact.CreatedAtInSec, artifact.LastUpdateInSec, metadata[0], artifact.NumberValue}})
	}
	return record, nil
}

func (dialect migrationDialect) checkArtifactTransactionLimits(ctx context.Context, db *gorm.DB, plan Plan, targetExists bool) error {
	artifacts := plan.Artifacts
	for _, size := range plan.artifactSizes {
		if err := ctx.Err(); err != nil {
			return err
		}
		record, err := artifactMigrationRecord(artifacts[:size])
		if err != nil {
			return err
		}
		artifacts = artifacts[size:]
		bytes := estimatedRecordBytes(record)
		if size <= migrationBatchRows && bytes <= maxArtifactTransactionBytes {
			continue
		}
		source := plan.sourceByUUID[record[0].values[0].(string)]
		limitErr := fmt.Errorf("%s exceeds the artifact transaction limit: %d destination rows, %d estimated bytes (maximum %d rows and %d estimated bytes); preserve the source and use a migration path that supports this record",
			source, size, bytes, migrationBatchRows, maxArtifactTransactionBytes)
		if !targetExists {
			return limitErr
		}
		// A retry may encounter a complete record committed by an older
		// migrator. Verify its fields without requiring it to be written again.
		stream := artifactMigrationStream()
		stream.records = [][]migrationRow{record}
		if err := stream.sync(ctx, db, dialect, plan.sourceByUUID, true); err != nil {
			return fmt.Errorf("%w: verify existing artifact: %w", limitErr, err)
		}
	}
	return nil
}

func (dialect migrationDialect) syncArtifacts(ctx context.Context, db *gorm.DB, plan Plan, verifyOnly bool) error {
	stream := artifactMigrationStream()
	artifacts := plan.Artifacts
	for _, size := range plan.artifactSizes {
		record, err := artifactMigrationRecord(artifacts[:size])
		if err != nil {
			return err
		}
		stream.records = append(stream.records, record)
		artifacts = artifacts[size:]
	}
	return stream.sync(ctx, db, dialect, plan.sourceByUUID, verifyOnly)
}

func (dialect migrationDialect) syncLinks(ctx context.Context, db *gorm.DB, plan Plan, verifyOnly bool) error {
	stream := migrationStream{table: "artifact_tasks",
		columns: linkMigrationColumns,
		json:    linkMigrationJSON,
	}
	for _, link := range plan.Links {
		var producer any
		if link.Producer != nil {
			encoded, err := encodeMigrationJSON(link.Producer)
			if err != nil {
				return err
			}
			producer = encoded[0]
		}
		stream.records = append(stream.records, []migrationRow{{[]any{
			link.UUID, link.ArtifactID, link.TaskID, int32(link.Type), link.Iteration, link.RunUUID, producer, link.ArtifactKey,
		}}})
	}
	return stream.sync(ctx, db, dialect, plan.sourceByUUID, verifyOnly)
}
