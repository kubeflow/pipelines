// Copyright 2026 The Kubeflow Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy at http://www.apache.org/licenses/LICENSE-2.0

package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
)

func TestRecurringRunAdoptionInventoryPreservesLegacyEvidence(t *testing.T) {
	db, d, _ := initializeDBAndStore()
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	orm, err := OpenTransferDB(db, "sqlite")
	require.NoError(t, err)
	store := NewRunStore(db, util.NewFakeTimeForEpoch(), d)
	for _, id := range []string{"direct", "legacy", "foreign"} {
		run := &model.Run{UUID: id, DisplayName: "scheduled-request", K8SName: "workflow", PipelineSpec: model.PipelineSpec{WorkflowSpecManifest: "persisted-spec"}}
		if id == "direct" {
			run.RecurringRunId = "job"
			run.Namespace = "explicit-ns"
			run.PipelineVersionId = "explicit-version"
		}
		if id == "foreign" {
			run.RecurringRunId = "other-job"
		}
		require.NoError(t, orm.Create(run).Error)
		if id == "direct" {
			_, err = store.GetRun(id)
			require.True(t, util.IsUserErrorCodeMatch(err, codes.NotFound), "expected the public API runtime-reporting guard, got %v", err)
		}
		for typ, value := range map[model.ResourceType]string{model.JobResourceType: "job", model.NamespaceResourceType: "legacy-ns", model.PipelineVersionResourceType: "legacy-version"} {
			require.NoError(t, orm.Create(&model.ResourceReference{ResourceUUID: id, ResourceType: model.RunResourceType, ReferenceType: typ, ReferenceUUID: value}).Error)
		}
	}
	// The schema permits only one fallback of each type per run, across dialects.
	require.Error(t, orm.Create(&model.ResourceReference{ResourceUUID: "legacy", ResourceType: model.RunResourceType, ReferenceType: model.NamespaceResourceType, ReferenceUUID: "conflicting-ns"}).Error)

	runs, err := store.ListRunsForRecurringRunAdoption(context.Background(), "job")
	require.NoError(t, err)
	require.Len(t, runs, 2)
	require.Equal(t, "direct", runs[0].UUID)
	require.Equal(t, "explicit-ns", runs[0].Namespace)
	require.Equal(t, "explicit-version", runs[0].PipelineVersionId)
	require.Equal(t, "legacy", runs[1].UUID)
	require.Equal(t, "legacy-ns", runs[1].Namespace)
	require.Equal(t, "legacy-version", runs[1].PipelineVersionId)
	for _, run := range runs {
		require.Equal(t, "job", run.RecurringRunId)
		require.EqualValues(t, "persisted-spec", run.WorkflowSpecManifest)
		require.Empty(t, run.WorkflowRuntimeManifest)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = store.ListRunsForRecurringRunAdoption(ctx, "job")
	require.ErrorContains(t, err, "context canceled")
}

func TestRecurringRunAdoptionQueryDialects(t *testing.T) {
	for _, name := range []string{"mysql", "pgx", "sqlite"} {
		t.Run(name, func(t *testing.T) {
			d := dialect.NewDBDialect(name)
			query, _, err := d.FinalizeSelect(recurringRunAdoptionQuery(d.QuoteIdentifier, "job"))
			require.NoError(t, err)
			for _, unwanted := range []string{"run_metrics", "tasks", "PipelineRuntimeManifest", "PipelineSpecManifest", "LIMIT"} {
				require.NotContains(t, query, unwanted)
			}
			require.Contains(t, query, d.QuoteIdentifier("WorkflowSpecManifest"))
			if name == "pgx" {
				require.NotContains(t, query, "?")
			}
		})
	}
}

func TestRecurringRunInventoryStreamsLargeHistory(t *testing.T) {
	db, d, _ := initializeDBAndStore()
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	orm, err := OpenTransferDB(db, "sqlite")
	require.NoError(t, err)
	const count = 1205
	for i := 0; i < count; i++ {
		require.NoError(t, orm.Create(&model.Run{UUID: fmt.Sprintf("history-%04d", i), RecurringRunId: "large-job"}).Error)
	}
	store := NewRunStore(db, util.NewFakeTimeForEpoch(), d)
	seen := 0
	err = store.VisitRunsForRecurringRunAdoption(context.Background(), "large-job", func(run *model.Run) error {
		require.Equal(t, fmt.Sprintf("history-%04d", seen), run.UUID)
		seen++
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, count, seen)

	// An error beyond the old limit must stop the scan and remain actionable.
	rejected := errors.New("conflicting scheduling evidence")
	seen = 0
	err = store.VisitRunsForRecurringRunAdoption(context.Background(), "large-job", func(run *model.Run) error {
		seen++
		if seen == 1100 {
			return rejected
		}
		return nil
	})
	require.ErrorIs(t, err, rejected)
	require.Equal(t, 1100, seen)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	seen = 0
	err = store.VisitRunsForRecurringRunAdoption(ctx, "large-job", func(run *model.Run) error {
		seen++
		cancel()
		return nil
	})
	require.ErrorContains(t, err, "context canceled")
	require.Equal(t, 1, seen)

	// Early exits close their cursor and do not prevent a complete retry.
	runs, err := store.ListRunsForRecurringRunAdoption(context.Background(), "large-job")
	require.NoError(t, err)
	require.Len(t, runs, count)
}

func TestRecurringRunInventoryCancelsStalledVisitor(t *testing.T) {
	db, d, _ := initializeDBAndStore()
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	orm, err := OpenTransferDB(db, "sqlite")
	require.NoError(t, err)
	require.NoError(t, orm.Create(&model.Run{UUID: "history", RecurringRunId: "job"}).Error)
	store := NewRunStore(db, util.NewFakeTimeForEpoch(), d)
	err = store.visitRunsForRecurringRunAdoption(context.Background(), "job", func(run *model.Run) error {
		time.Sleep(50 * time.Millisecond)
		return nil
	}, 10*time.Millisecond)
	require.ErrorContains(t, err, "context canceled")
	// Cancellation also closes the cursor, permitting another complete inventory.
	runs, err := store.ListRunsForRecurringRunAdoption(context.Background(), "job")
	require.NoError(t, err)
	require.Len(t, runs, 1)
}

func TestRecurringRunAdoptionWideHistory(t *testing.T) {
	db, d := NewFakeDBOrFatal()
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	testAdoptionWideHistory(t, db, d)
}

func testAdoptionWideHistory(t *testing.T, db *sql.DB, d dialect.DBDialect) {
	t.Helper()
	jobColumn := d.QuoteIdentifier("JobUUID")
	if d.Name() == "mysql" {
		jobColumn += "(191)" // Match the online index created at startup.
	}
	_, err := db.Exec("CREATE INDEX idx_run_details_job_uuid ON run_details (" + jobColumn + ")")
	require.NoError(t, err)
	orm, err := OpenTransferDB(db, d.Name())
	require.NoError(t, err)
	manifest := model.LargeText(strings.Repeat("x", 16<<10))
	history := make([]model.Run, 2048)
	for i := range history {
		history[i].UUID = fmt.Sprintf("wide-%04d", i)
		history[i].WorkflowSpecManifest = manifest
		history[i].WorkflowRuntimeManifest = manifest
	}
	require.NoError(t, orm.CreateInBatches(history, 16).Error)
	want := []string{"wide-0001", "wide-1000", "wide-2047"}
	for _, id := range want {
		require.NoError(t, orm.Create(&model.ResourceReference{ResourceUUID: id, ResourceType: model.RunResourceType, ReferenceType: model.JobResourceType, ReferenceUUID: "target"}).Error)
	}
	// Include both empty-string and NULL legacy associations.
	require.NoError(t, orm.Model(&model.Run{}).Where(d.QuoteIdentifier("UUID")+" <> ?", "wide-2047").UpdateColumn("JobUUID", "").Error)
	require.NoError(t, orm.Model(&model.Run{}).Where(&model.Run{UUID: "wide-1000"}).UpdateColumn("JobUUID", "target").Error)
	store := NewRunStore(db, util.NewFakeTimeForEpoch(), d)
	ids, err := store.ListRunIDsForRecurringRun("target")
	require.NoError(t, err)
	require.Equal(t, want, ids)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var seen []string
	err = store.VisitRunsForRecurringRunAdoption(ctx, "target", func(run *model.Run) error {
		seen = append(seen, run.UUID)
		require.EqualValues(t, manifest, run.WorkflowSpecManifest)
		require.EqualValues(t, manifest, run.WorkflowRuntimeManifest)
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, want, seen)
}

func TestRecurringRunAdoptionProductionQueries(t *testing.T) {
	for _, driver := range []string{"mysql", "pgx"} {
		t.Run(driver, func(t *testing.T) {
			dbs, d := recurringIntegrationDatabases(t, driver)
			t.Run("wide-history", func(t *testing.T) { testAdoptionWideHistory(t, dbs[0], d) })
			t.Run("cancel", func(t *testing.T) {
				testAdoptionCancellation(t, dbs, d)
			})
		})
	}
}

func testAdoptionCancellation(t *testing.T, dbs []*sql.DB, d dialect.DBDialect) {
	t.Helper()
	// Keep the table locked until the server stops the blocked SELECT.
	// The inventory and its cancellation must share one pool slot.
	dbs[0].SetMaxOpenConns(1)
	var session int64
	idQuery := "SELECT CONNECTION_ID()"
	active := "SELECT COUNT(*) FROM information_schema.processlist WHERE ID = ? AND INFO LIKE '%run_details%'"
	if d.Name() == "pgx" {
		idQuery = "SELECT pg_backend_pid()"
		active = "SELECT COUNT(*) FROM pg_stat_activity WHERE pid = $1 AND state = 'active' AND query LIKE '%run_details%'"
		tx, err := dbs[1].Begin()
		require.NoError(t, err)
		defer tx.Rollback()
		_, err = tx.Exec("LOCK TABLE run_details IN ACCESS EXCLUSIVE MODE")
		require.NoError(t, err)
	} else {
		_, err := dbs[1].Exec("LOCK TABLES run_details WRITE")
		require.NoError(t, err)
		defer dbs[1].Exec("UNLOCK TABLES")
	}
	require.NoError(t, dbs[0].QueryRow(idQuery).Scan(&session))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	done := make(chan error, 1)
	store := NewRunStore(dbs[0], util.NewFakeTimeForEpoch(), d)
	go func() {
		_, err := store.ListRunsForRecurringRunAdoption(ctx, "target")
		done <- err
	}()
	waitFor := func(want int) {
		t.Helper()
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			var count int
			require.NoError(c, dbs[2].QueryRow(active, session).Scan(&count))
			require.Equal(c, want, count)
		}, 5*time.Second, 20*time.Millisecond)
	}
	waitFor(1)
	cancel()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(7 * time.Second):
		t.Fatal("adoption did not stop after cancellation")
	}
	waitFor(0)
}
