// Copyright 2026 The Kubeflow Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://www.apache.org/licenses/LICENSE-2.0

package storage

import (
	"context"
	"database/sql"
	"testing"

	"github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/stretchr/testify/require"
)

func TestRecurringRunAdoptionInventoryIncludesRetryHistory(t *testing.T) {
	database, _, _ := initializeDBAndStore()
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	testRecurringRunAdoptionRetryHistory(t, database, "sqlite")
}

func TestRecurringRunAdoptionRetryHistoryProductionDatabases(t *testing.T) {
	for _, driver := range []string{"mysql", "pgx"} {
		t.Run(driver, func(t *testing.T) {
			databases, _ := recurringIntegrationDatabases(t, driver)
			testRecurringRunAdoptionRetryHistory(t, databases[0], driver)
		})
	}
}

func testRecurringRunAdoptionRetryHistory(t *testing.T, database *sql.DB, driver string) {
	t.Helper()
	clock := util.NewFakeTimeForEpoch()
	databaseDialect := dialect.NewDBDialect(driver)
	jobs := NewJobStore(database, clock, nil, databaseDialect)
	_, err := jobs.CreateJob(&model.Job{UUID: "legacy-schedule", Namespace: "tenant"})
	require.NoError(t, err)
	store := NewRunStore(database, clock, databaseDialect)
	_, err = store.CreateRun(&model.Run{
		UUID: "retried-run", Namespace: "tenant", RecurringRunId: "legacy-schedule",
		RunDetails: model.RunDetails{
			CreatedAtInSec: 100, ScheduledAtInSec: 90, State: model.RuntimeStateSucceeded,
			StateHistory: []*model.RuntimeStatus{
				{UpdateTimeInSec: 110, State: model.RuntimeStateFailed},
				{UpdateTimeInSec: 201, State: model.RuntimeStateRunning},
				{UpdateTimeInSec: 220, State: model.RuntimeStateSucceeded},
			},
		},
	})
	require.NoError(t, err)
	runs, err := store.ListRunsForRecurringRunAdoption(context.Background(), "legacy-schedule")
	require.NoError(t, err)
	require.Len(t, runs, 1)
	require.JSONEq(t, `[{"UpdateTimeInSec":110,"State":"FAILED"},{"UpdateTimeInSec":201,"State":"RUNNING"},{"UpdateTimeInSec":220,"State":"SUCCEEDED"}]`, string(runs[0].StateHistoryString))
	require.EqualValues(t, 100, runs[0].CreatedAtInSec)
}
