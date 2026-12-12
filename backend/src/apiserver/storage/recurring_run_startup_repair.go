// Copyright 2026 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type RecurringRunStartupRepair struct {
	RecurringRunMigrationCandidate
	Err error
}

type startupRepairPage struct {
	globalChecked, globalValid bool
}

// PrepareRecurringRunStartupRepairs records bounded, durable repair work before
// the startup scan advances. Only existing trusted SQL state is eligible; this
// never imports progress or recreates a deleted schedule. A failed Kubernetes
// update remains visible to the normal pending reconciliation scan.
func PrepareRecurringRunStartupRepairs(db *gorm.DB, afterID string, limit uint64, now int64) ([]RecurringRunStartupRepair, error) {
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
	var result []RecurringRunStartupRepair
	var page startupRepairPage
	for _, job := range jobs {
		if err := db.Statement.Context.Err(); err != nil {
			return result, err
		}
		// A blocked job must leave time for independent transactions.
		ctx, cancel := context.WithTimeout(db.Statement.Context, 30*time.Second)
		err := page.prepare(db.WithContext(ctx), job.UUID, now)
		cancel()
		result = append(result, RecurringRunStartupRepair{
			RecurringRunMigrationCandidate: RecurringRunMigrationCandidate{ID: job.UUID, Namespace: job.Namespace, Name: job.K8SName, Enabled: job.Enabled},
			Err:                            err,
		})
	}
	return result, nil
}

// RetryRecurringRunStartupRepair repeats only the transaction which failed.
// Its previous receipt may still say Ready, so the pending scan cannot find it.
func RetryRecurringRunStartupRepair(db *gorm.DB, id string, now int64) error {
	var page startupRepairPage
	return page.prepare(db, id, now)
}

func (page *startupRepairPage) prepare(db *gorm.DB, id string, now int64) error {
	q := db.Statement.Quote
	return db.Transaction(func(tx *gorm.DB) error {
		var locked model.Job
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("UUID").Where(q("UUID")+" = ?", id).Take(&locked).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		var count int64
		if err := tx.Model(&model.RecurringRunState{}).Where(&model.RecurringRunState{JobUUID: id}).Count(&count).Error; err != nil {
			return err
		}
		if count == 0 {
			return nil
		}
		var existing int64
		if err := tx.Model(&model.RecurringRunAdoption{}).Where(&model.RecurringRunAdoption{ID: legacyRecurringRunRecordPrefix + id}).Count(&existing).Error; err != nil {
			return err
		}
		if existing == 0 {
			// A per-record seal must not override invalid global provenance.
			if !page.globalChecked {
				global, err := GetLegacyRecurringRunAdoption(tx)
				if err != nil {
					return err
				}
				_, err = legacyAdoptionIDs(global)
				page.globalChecked, page.globalValid = true, err == nil
			}
			if !page.globalValid {
				// Keep this candidate blocked by its invalid provenance, but let
				// later schedules with valid per-record receipts be repaired.
				return nil
			}
		}
		ids, err := json.Marshal([]string{id})
		if err != nil {
			return err
		}
		receipt := model.RecurringRunAdoption{ID: legacyRecurringRunRecordPrefix + id, AdoptedCount: 1, CompletedAt: now, JobIDs: model.LargeText(ids)}
		// Existing inventory is retained, including malformed inventory that must
		// fail validation rather than be silently replaced by startup repair.
		return tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "ID"}}, DoUpdates: clause.Assignments(map[string]any{"Ready": false})}).Create(&receipt).Error
	})
}
