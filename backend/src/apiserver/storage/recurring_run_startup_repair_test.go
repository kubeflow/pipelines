// Copyright 2026 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"fmt"
	"testing"

	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestStartupRepairPagesPersistWorkWithoutReseeding(t *testing.T) {
	sqlDB, _, jobs := initializeDBAndStore()
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	db, err := gorm.Open(sqlite.New(sqlite.Config{Conn: sqlDB}), &gorm.Config{})
	require.NoError(t, err)
	state, err := jobs.ClaimRecurringRun("1", "pending", 0, 100, 110, "")
	require.NoError(t, err)
	_, err = jobs.CreateJob(&model.Job{UUID: "z-disabled", Namespace: "n1", Enabled: false})
	require.NoError(t, err)
	_, err = jobs.CreateJob(&model.Job{UUID: "z-missing", Namespace: "n1", Enabled: false})
	require.NoError(t, err)
	require.NoError(t, db.Delete(&model.RecurringRunState{}, &model.RecurringRunState{JobUUID: "z-missing"}).Error)
	// A page locks only its bounded job inventory, and records repair durably.
	page, err := PrepareRecurringRunStartupRepairs(db, "", 1, 200)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Equal(t, "1", page[0].ID)
	receipt, err := GetLegacyRecurringRunAdoptionForJob(db, "1")
	require.NoError(t, err)
	require.False(t, receipt.Ready)
	actual, err := jobs.GetRecurringRunState("1")
	require.NoError(t, err)
	require.Equal(t, state, actual)
	pending, err := ListPendingLegacyRecurringRunAdoptions(db, "", 100)
	require.NoError(t, err)
	require.Contains(t, []string{pending[0].ID, pending[len(pending)-1].ID}, "1")
	page, err = PrepareRecurringRunStartupRepairs(db, "z-", 100, 200)
	require.NoError(t, err)
	require.Len(t, page, 2)
	require.False(t, page[0].Enabled)
	receipt, err = GetLegacyRecurringRunAdoptionForJob(db, "z-disabled")
	require.NoError(t, err)
	require.False(t, receipt.Ready)
	_, err = jobs.GetRecurringRunState("z-missing")
	require.Error(t, err)
	_, err = PrepareRecurringRunStartupRepairs(db, "", 0, 200)
	require.Error(t, err)
}

func TestStartupRepairSkipsMalformedGlobalReceiptWithoutStarvingSealedJobs(t *testing.T) {
	sqlDB, _, jobs := initializeDBAndStore()
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	db, err := gorm.Open(sqlite.New(sqlite.Config{Conn: sqlDB}), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Delete(&model.RecurringRunAdoption{}, &model.RecurringRunAdoption{ID: legacyRecurringRunRecordPrefix + "1"}).Error)
	require.NoError(t, db.Create(&model.RecurringRunAdoption{ID: LegacyRecurringRunAdoptionID, AdoptedCount: 1, JobIDs: `["1","1"]`, Ready: true}).Error)
	_, err = jobs.CreateJob(&model.Job{UUID: "z-sealed", Namespace: "n1", Enabled: false})
	require.NoError(t, err)
	page, err := PrepareRecurringRunStartupRepairs(db, "", 100, 200)
	require.NoError(t, err)
	require.Equal(t, "1", page[0].ID)
	require.Equal(t, "z-sealed", page[len(page)-1].ID)
	_, err = GetLegacyRecurringRunAdoptionForJob(db, "1")
	require.ErrorContains(t, err, "invalid legacy adoption inventory")
	sealed, err := GetLegacyRecurringRunAdoptionForJob(db, "z-sealed")
	require.NoError(t, err)
	require.False(t, sealed.Ready)
	var count int64
	require.NoError(t, db.Model(&model.RecurringRunAdoption{}).Where(&model.RecurringRunAdoption{ID: legacyRecurringRunRecordPrefix + "1"}).Count(&count).Error)
	require.Zero(t, count)
}

func TestPendingRepairScanIsolatesMalformedGlobalInventory(t *testing.T) {
	for _, ready := range []bool{false, true} {
		t.Run(fmt.Sprint(ready), func(t *testing.T) {
			sqlDB, _, jobs := initializeDBAndStore()
			t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
			db, err := gorm.Open(sqlite.New(sqlite.Config{Conn: sqlDB}), &gorm.Config{})
			require.NoError(t, err)
			require.NoError(t, db.Delete(&model.RecurringRunAdoption{}, &model.RecurringRunAdoption{ID: legacyRecurringRunRecordPrefix + "1"}).Error)
			require.NoError(t, db.Create(&model.RecurringRunAdoption{ID: LegacyRecurringRunAdoptionID, AdoptedCount: 1, JobIDs: `["1","1"]`, Ready: ready}).Error)
			_, err = jobs.CreateJob(&model.Job{UUID: "z-sealed", Namespace: "n1", Enabled: false})
			require.NoError(t, err)
			_, err = PrepareRecurringRunStartupRepairs(db, "", 100, 200)
			require.NoError(t, err)
			page, err := ListPendingLegacyRecurringRunAdoptions(db, "", 100)
			require.NoError(t, err)
			require.Equal(t, "z-sealed", page[len(page)-1].ID)
			_, err = GetLegacyRecurringRunAdoptionForJob(db, "1")
			require.ErrorContains(t, err, "invalid legacy adoption inventory")
			if !ready {
				require.Equal(t, "1", page[0].ID)
			}
			require.NoError(t, SynchronizeLegacyRecurringRunAdoption(db, "z-sealed", func(*model.Job, *model.RecurringRunState) error { return nil }))
			receipt, err := GetLegacyRecurringRunAdoptionForJob(db, "z-sealed")
			require.NoError(t, err)
			require.True(t, receipt.Ready)
		})
	}
}

func TestStartupRepairReadsGlobalReceiptOncePerPage(t *testing.T) {
	sqlDB, _, jobs := initializeDBAndStore()
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	db, err := gorm.Open(sqlite.New(sqlite.Config{Conn: sqlDB}), &gorm.Config{})
	require.NoError(t, err)
	for i := 0; i < 3; i++ {
		_, err := jobs.CreateJob(&model.Job{UUID: fmt.Sprintf("extra-%d", i), Namespace: "n1", Enabled: false})
		require.NoError(t, err)
	}
	require.NoError(t, db.Where("1 = 1").Delete(&model.RecurringRunAdoption{}).Error)
	reads := 0
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("count-global", func(tx *gorm.DB) {
		if tx.Statement.Table == "recurring_run_adoptions" {
			for _, value := range tx.Statement.Vars {
				if id, ok := value.(string); ok && id == LegacyRecurringRunAdoptionID {
					reads++
				}
			}
		}
	}))
	_, err = PrepareRecurringRunStartupRepairs(db, "", 100, 200)
	require.NoError(t, err)
	require.Equal(t, 1, reads, "global receipt must not be loaded for every candidate")
}

func TestStartupRepairContinuesAfterRecordRollback(t *testing.T) {
	sqlDB, _, jobs := initializeDBAndStore()
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	db, err := gorm.Open(sqlite.New(sqlite.Config{Conn: sqlDB}), &gorm.Config{})
	require.NoError(t, err)
	for _, id := range []string{"zz-a", "zz-b", "zz-c"} {
		_, err := jobs.CreateJob(&model.Job{UUID: id, Namespace: "n1"})
		require.NoError(t, err)
		receipt, err := GetLegacyRecurringRunAdoptionForJob(db, id)
		require.NoError(t, err)
		require.True(t, receipt.Ready)
	}
	require.NoError(t, db.Exec(fmt.Sprintf("CREATE TRIGGER reject_b BEFORE UPDATE ON recurring_run_adoptions WHEN NEW.ID = '%szz-b' BEGIN SELECT RAISE(ABORT, 'record unavailable'); END", legacyRecurringRunRecordPrefix)).Error)
	page, err := PrepareRecurringRunStartupRepairs(db, "zz-", 3, 200)
	require.NoError(t, err)
	require.Len(t, page, 3)
	require.NoError(t, page[0].Err)
	require.ErrorContains(t, page[1].Err, "record unavailable")
	require.NoError(t, page[2].Err)
	for _, repair := range page {
		receipt, err := GetLegacyRecurringRunAdoptionForJob(db, repair.ID)
		require.NoError(t, err)
		require.Equal(t, repair.ID == "zz-b", receipt.Ready)
	}
	require.NoError(t, db.Exec("DROP TRIGGER reject_b").Error)
	require.NoError(t, RetryRecurringRunStartupRepair(db, "zz-b", 201))
	receipt, err := GetLegacyRecurringRunAdoptionForJob(db, "zz-b")
	require.NoError(t, err)
	require.False(t, receipt.Ready)
}
