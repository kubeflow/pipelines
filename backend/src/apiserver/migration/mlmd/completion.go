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
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"math"
	"slices"
	"strings"

	"gorm.io/gorm"
)

// Change the version when the projections or value encoding change.
const completionEvidenceVersion = 1

var errCleanupEvidence = errors.New("MLMD cleanup evidence")

type tableEvidence struct {
	Rows   *int   `json:"rows"`
	Digest string `json:"sha256"`
}

type completionEvidence struct {
	Version int                      `json:"version"`
	Tables  map[string]tableEvidence `json:"tables"`
}

type evidenceProjection struct {
	table       string
	columns     []string
	jsonColumns map[string]bool
}

var evidenceProjections = []evidenceProjection{
	{"tasks", append(slices.Clone(taskMigrationColumns), "ParentTaskUUID"), taskMigrationJSON},
	{"artifacts", artifactMigrationColumns, artifactMigrationJSON},
	{"artifact_tasks", linkMigrationColumns, linkMigrationJSON},
}

func (e completionEvidence) reportCounts(report *Report) {
	report.Tasks = *e.Tables["tasks"].Rows
	report.Artifacts = *e.Tables["artifacts"].Rows
	report.Links = *e.Tables["artifact_tasks"].Rows
}

func markMigrationComplete(ctx context.Context, db *gorm.DB, evidence completionEvidence) error {
	db = db.WithContext(ctx)
	if err := db.Exec("CREATE TABLE IF NOT EXISTS mlmd_migration_complete (ID tinyint NOT NULL PRIMARY KEY, Evidence JSON NULL) ENGINE=InnoDB").Error; err != nil {
		return err
	}
	present, err := columnExists(ctx, db, "mlmd_migration_complete", "Evidence")
	if err != nil {
		return err
	}
	if !present {
		if err := db.Exec("ALTER TABLE mlmd_migration_complete ADD COLUMN Evidence JSON NULL, ALGORITHM=INSTANT").Error; err != nil {
			return fmt.Errorf("add evidence to the legacy validation marker while retaining the task backup: %w", err)
		}
	}
	data, err := json.Marshal(evidence)
	if err != nil {
		return err
	}
	return db.Exec("INSERT INTO mlmd_migration_complete (ID, Evidence) VALUES (1, ?) ON DUPLICATE KEY UPDATE Evidence=?", string(data), string(data)).Error
}

func readCompletionEvidence(ctx context.Context, db *gorm.DB) (completionEvidence, error) {
	var evidence completionEvidence
	present, err := columnExists(ctx, db, "mlmd_migration_complete", "Evidence")
	if err != nil {
		return evidence, err
	}
	if !present {
		return evidence, fmt.Errorf("%w is missing from the legacy validation marker", errCleanupEvidence)
	}
	var data []byte
	err = db.Raw("SELECT Evidence FROM mlmd_migration_complete WHERE ID=1").Row().Scan(&data)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && len(data) == 0) {
		return evidence, fmt.Errorf("%w is missing from the validation marker", errCleanupEvidence)
	}
	if err != nil {
		return evidence, err
	}
	if err := json.Unmarshal(data, &evidence); err != nil {
		return evidence, fmt.Errorf("%w has an invalid format", errCleanupEvidence)
	}
	if evidence.Version != completionEvidenceVersion {
		return evidence, fmt.Errorf("%w has unsupported version %d", errCleanupEvidence, evidence.Version)
	}
	if len(evidence.Tables) != len(evidenceProjections) {
		return evidence, fmt.Errorf("%w has an invalid table inventory", errCleanupEvidence)
	}
	for _, projection := range evidenceProjections {
		table := evidence.Tables[projection.table]
		digest, err := hex.DecodeString(table.Digest)
		if table.Rows == nil || *table.Rows < 0 || err != nil || len(digest) != sha256.Size {
			return evidence, fmt.Errorf("%w is invalid for %s", errCleanupEvidence, projection.table)
		}
	}
	return evidence, nil
}

func verifyRecordedCompletion(ctx context.Context, db *gorm.DB, report *Report) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		expected, err := readCompletionEvidence(ctx, tx)
		if err != nil {
			return err
		}
		actual, err := captureCompletionEvidence(tx)
		if err != nil {
			return err
		}
		for _, projection := range evidenceProjections {
			want, got := expected.Tables[projection.table], actual.Tables[projection.table]
			if *want.Rows != *got.Rows {
				return fmt.Errorf("%w mismatch for %s: validated %d rows, found %d", errCleanupEvidence, projection.table, *want.Rows, *got.Rows)
			}
			if want.Digest != got.Digest {
				return fmt.Errorf("%w mismatch for %s: validated row content changed", errCleanupEvidence, projection.table)
			}
		}
		actual.reportCounts(report)
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
}

// Record the same read view that passed the source checks. The database lock
// and writer fence remain in effect after this snapshot and through the drop.
func (dialect migrationDialect) validateCompletion(ctx context.Context, db *gorm.DB, plan Plan, report *Report) (evidence completionEvidence, err error) {
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := dialect.verifyMigratedFields(ctx, tx, plan); err != nil {
			return err
		}
		if err := verifyParents(ctx, tx, plan); err != nil {
			return err
		}
		var err error
		evidence, err = captureCompletionEvidence(tx)
		if err != nil {
			return err
		}
		evidence.reportCounts(report)
		if report.Tasks != len(plan.Tasks) || report.Artifacts != len(plan.Artifacts) || report.Links != len(plan.Links) {
			return fmt.Errorf("migrated table counts do not match the verified source graph")
		}
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	return evidence, err
}

func captureCompletionEvidence(db *gorm.DB) (completionEvidence, error) {
	evidence := completionEvidence{Version: completionEvidenceVersion, Tables: make(map[string]tableEvidence, len(evidenceProjections))}
	for _, projection := range evidenceProjections {
		rows, err := projection.digest(db)
		if err != nil {
			return evidence, fmt.Errorf("read %s for MLMD completion: %w", projection.table, err)
		}
		evidence.Tables[projection.table] = rows
	}
	return evidence, nil
}

func (projection evidenceProjection) digest(db *gorm.DB) (tableEvidence, error) {
	fields := make([]string, 0, len(projection.columns)+1)
	for _, column := range projection.columns {
		fields = append(fields, "native.`"+column+"`")
	}
	from := " FROM `" + projection.table + "` AS native"
	verifyRun := projection.table == "tasks"
	if verifyRun {
		fields = append(fields, "owner.UUID")
		from += " LEFT JOIN run_details AS owner ON owner.UUID=native.RunUUID"
	}
	query := "SELECT " + strings.Join(fields, ",") + from
	digest := sha256.New()
	appendDigestField(digest, []byte(fmt.Sprintf("MLMD completion v%d %s", completionEvidenceVersion, projection.table)))

	const pageSize = 100
	var count int
	var cursor string
	for {
		pageQuery := query
		args := []any{pageSize}
		if count != 0 {
			pageQuery += " WHERE native.UUID > ?"
			args = []any{cursor, pageSize}
		}
		pageQuery += " ORDER BY native.UUID LIMIT ?"
		rows, err := db.Raw(pageQuery, args...).Rows()
		if err != nil {
			return tableEvidence{}, err
		}
		pageCount, lastID, err := projection.digestPage(rows, digest, verifyRun)
		if err != nil {
			return tableEvidence{}, err
		}
		count += pageCount
		if pageCount < pageSize {
			return tableEvidence{Rows: &count, Digest: hex.EncodeToString(digest.Sum(nil))}, nil
		}
		cursor = lastID
	}
}

func (projection evidenceProjection) digestPage(rows *sql.Rows, digest hash.Hash, verifyRun bool) (int, string, error) {
	defer rows.Close()
	values := make([]sql.RawBytes, len(projection.columns))
	destinations := make([]any, 0, len(values)+1)
	var metricValue sql.NullFloat64
	for i, column := range projection.columns {
		if column == "NumberValue" {
			destinations = append(destinations, &metricValue)
		} else {
			destinations = append(destinations, &values[i])
		}
	}
	var owner sql.RawBytes
	if verifyRun {
		destinations = append(destinations, &owner)
	}
	var count int
	var lastID string
	for rows.Next() {
		if err := rows.Scan(destinations...); err != nil {
			return 0, "", err
		}
		if verifyRun && owner == nil {
			return 0, "", fmt.Errorf("%w: task %q references a missing run", errCleanupEvidence, values[0])
		}
		for i, column := range projection.columns {
			value := []byte(values[i])
			switch {
			case column == "NumberValue" && metricValue.Valid:
				value = binary.BigEndian.AppendUint64(nil, math.Float64bits(metricValue.Float64))
			case value != nil && projection.jsonColumns[column]:
				decoder := json.NewDecoder(bytes.NewReader(value))
				decoder.UseNumber()
				var document any
				if err := decoder.Decode(&document); err != nil {
					return 0, "", fmt.Errorf("decode %s for row %q: %w", column, values[0], err)
				}
				encoded, err := json.Marshal(document)
				if err != nil {
					return 0, "", fmt.Errorf("encode %s for row %q: %w", column, values[0], err)
				}
				value = encoded
			}
			appendDigestField(digest, value)
		}
		count++
		lastID = string(values[0])
	}
	return count, lastID, rows.Err()
}

func appendDigestField(digest hash.Hash, value []byte) {
	// Zero frames SQL NULL. Every present value includes its byte length plus one.
	var size uint64
	if value != nil {
		size = uint64(len(value)) + 1
	}
	var frame [binary.MaxVarintLen64]byte
	length := binary.PutUvarint(frame[:], size)
	_, _ = digest.Write(frame[:length])
	_, _ = digest.Write(value)
}
