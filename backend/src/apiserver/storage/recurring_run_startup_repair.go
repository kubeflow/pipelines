// Copyright 2026 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// PrepareRecurringRunStartupRepairs records bounded, durable repair work before
// the startup scan advances. Only existing trusted SQL state is eligible; this
// never imports progress or recreates a deleted schedule. A failed Kubernetes
// update remains visible to the normal pending reconciliation scan.
func PrepareRecurringRunStartupRepairs(db *gorm.DB, afterID string, limit uint64, now int64) ([]RecurringRunMigrationCandidate, error) {
	if limit == 0 || limit > 1000 {
		return nil, fmt.Errorf("repair page size must be between 1 and 1000")
	}
	// The keyset scan must not lock the UUID range: in InnoDB that would
	// prevent inserts into gaps between these jobs for the whole repair page.
	q := db.Statement.Quote
	var jobs []model.Job
	if err := db.Select("UUID", "Namespace", "Name", "Enabled").Where(q("UUID")+" > ?", afterID).Order(q("UUID")).Limit(int(limit)).Find(&jobs).Error; err != nil {
		return nil, err
	}
	var result []RecurringRunMigrationCandidate
	globalChecked, globalValid := false, false
	for _, job := range jobs {
		result = append(result, RecurringRunMigrationCandidate{ID: job.UUID, Namespace: job.Namespace, Name: job.K8SName, Enabled: job.Enabled})
		err := db.Transaction(func(tx *gorm.DB) error {
			var locked model.Job
			err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("UUID").Where(q("UUID")+" = ?", job.UUID).Take(&locked).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			var count int64
			if err := tx.Model(&model.RecurringRunState{}).Where(&model.RecurringRunState{JobUUID: job.UUID}).Count(&count).Error; err != nil {
				return err
			}
			if count == 0 {
				return nil
			}
			var existing int64
			if err := tx.Model(&model.RecurringRunAdoption{}).Where(&model.RecurringRunAdoption{ID: legacyRecurringRunRecordPrefix + job.UUID}).Count(&existing).Error; err != nil {
				return err
			}
			if existing == 0 {
				// A per-record seal must not override invalid global provenance.
				if !globalChecked {
					global, err := GetLegacyRecurringRunAdoption(tx)
					if err != nil {
						return err
					}
					_, err = legacyAdoptionIDs(global)
					globalChecked, globalValid = true, err == nil
				}
				if !globalValid {
					// Keep this candidate blocked by its invalid provenance, but let
					// later schedules with valid per-record receipts be repaired.
					return nil
				}
			}
			ids, err := json.Marshal([]string{job.UUID})
			if err != nil {
				return err
			}
			receipt := model.RecurringRunAdoption{ID: legacyRecurringRunRecordPrefix + job.UUID, AdoptedCount: 1, CompletedAt: now, JobIDs: model.LargeText(ids)}
			// Existing inventory is retained, including malformed inventory that must
			// fail validation rather than be silently replaced by startup repair.
			return tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "ID"}}, DoUpdates: clause.Assignments(map[string]any{"Ready": false})}).Create(&receipt).Error
		})
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}
