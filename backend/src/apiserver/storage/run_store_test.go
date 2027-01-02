// Copyright 2018 The Kubeflow Authors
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
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/apiserver/filter"
	"github.com/kubeflow/pipelines/backend/src/apiserver/list"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"k8s.io/apimachinery/pkg/util/json"
)

const (
	defaultFakeRunId      = "123e4567-e89b-12d3-a456-426655440020"
	defaultFakeRunIdTwo   = "123e4567-e89b-12d3-a456-426655440021"
	defaultFakeRunIdThree = "123e4567-e89b-12d3-a456-426655440023"
)

func testLargeTextPtr(s string) *model.LargeText {
	lt := model.LargeText(s)
	return &lt
}

func initializeRunStore() (*sql.DB, dialect.DBDialect, *RunStore) {
	db, testDialect := NewFakeDBOrFatal()
	expStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	if err != nil {
		panic(err)
	}
	expStore.CreateExperiment(&model.Experiment{Name: "exp1"})
	expStore, err = NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpIdTwo, nil), testDialect)
	if err != nil {
		panic(err)
	}
	expStore.CreateExperiment(&model.Experiment{Name: "exp2"})
	runStore := NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect)

	run1 := &model.Run{
		UUID:         "1",
		ExperimentId: defaultFakeExpId,
		K8SName:      "run1",
		DisplayName:  "run1",
		StorageState: model.StorageStateAvailable,
		Namespace:    "n1",
		RunDetails: model.RunDetails{
			CreatedAtInSec:          1,
			ScheduledAtInSec:        1,
			Conditions:              "Running",
			State:                   model.RuntimeStateRunning,
			WorkflowRuntimeManifest: "",
		},
		PipelineSpec: model.PipelineSpec{
			RuntimeConfig: model.RuntimeConfig{
				Parameters:   `[{"name":"param2","value":"world1"}]`,
				PipelineRoot: "gs://my-bucket/path/to/root/run1",
			},
		},
	}
	run2 := &model.Run{
		UUID:         "2",
		ExperimentId: defaultFakeExpId,
		K8SName:      "run2",
		DisplayName:  "run2",
		StorageState: model.StorageStateAvailable,
		Namespace:    "n2",
		RunDetails: model.RunDetails{
			CreatedAtInSec:          2,
			ScheduledAtInSec:        2,
			Conditions:              "Succeeded",
			State:                   model.RuntimeStateSucceeded,
			WorkflowRuntimeManifest: "",
		},
		PipelineSpec: model.PipelineSpec{
			RuntimeConfig: model.RuntimeConfig{
				Parameters:   `[{"name":"param2","value":"world2"}]`,
				PipelineRoot: "gs://my-bucket/path/to/root/run2",
			},
		},
	}

	run3 := &model.Run{
		UUID:         "3",
		ExperimentId: defaultFakeExpIdTwo,
		K8SName:      "run3",
		DisplayName:  "run3",
		Namespace:    "n3",
		StorageState: model.StorageStateAvailable,
		RunDetails: model.RunDetails{
			CreatedAtInSec:          3,
			ScheduledAtInSec:        3,
			Conditions:              "Succeeded",
			State:                   model.RuntimeStateSucceeded,
			WorkflowRuntimeManifest: "workflow3",
		},
		PipelineSpec: model.PipelineSpec{
			RuntimeConfig: model.RuntimeConfig{
				Parameters:   `[{"name":"param2","value":"world3"}]`,
				PipelineRoot: "gs://my-bucket/path/to/root/run3",
			},
		},
	}
	runStore.CreateRun(run1)
	runStore.CreateRun(run2)
	runStore.CreateRun(run3)

	return db, testDialect, runStore
}

func TestListRuns_Pagination(t *testing.T) {
	db, _, runStore := initializeRunStore()
	defer db.Close()

	expectedFirstPageRuns := []*model.Run{
		{
			UUID:         "1",
			ExperimentId: defaultFakeExpId,
			K8SName:      "run1",
			DisplayName:  "run1",
			Namespace:    "n1",
			StorageState: model.StorageStateAvailable,
			RunDetails: model.RunDetails{
				CreatedAtInSec:          1,
				ScheduledAtInSec:        1,
				Conditions:              "Running",
				State:                   model.RuntimeStateRunning,
				WorkflowRuntimeManifest: "",
				StateHistory: []*model.RuntimeStatus{
					{
						UpdateTimeInSec: 1,
						State:           model.RuntimeStateRunning,
					},
				},
			},

			PipelineSpec: model.PipelineSpec{
				RuntimeConfig: model.RuntimeConfig{
					Parameters:   "[{\"name\":\"param2\",\"value\":\"world1\"}]",
					PipelineRoot: "gs://my-bucket/path/to/root/run1",
				},
			},
		},
	}
	expectedFirstPageRuns[0] = expectedFirstPageRuns[0].ToV2()

	expectedSecondPageRuns := []*model.Run{
		{
			UUID:         "2",
			ExperimentId: defaultFakeExpId,
			K8SName:      "run2",
			DisplayName:  "run2",
			Namespace:    "n2",
			StorageState: model.StorageStateAvailable,
			RunDetails: model.RunDetails{
				CreatedAtInSec:          2,
				ScheduledAtInSec:        2,
				Conditions:              "Succeeded",
				State:                   model.RuntimeStateSucceeded,
				WorkflowRuntimeManifest: "",
				StateHistory: []*model.RuntimeStatus{
					{
						UpdateTimeInSec: 2,
						State:           model.RuntimeStateSucceeded,
					},
				},
			},

			PipelineSpec: model.PipelineSpec{
				RuntimeConfig: model.RuntimeConfig{
					Parameters:   "[{\"name\":\"param2\",\"value\":\"world2\"}]",
					PipelineRoot: "gs://my-bucket/path/to/root/run2",
				},
			},
		},
	}
	expectedSecondPageRuns[0] = expectedSecondPageRuns[0].ToV2()

	opts, err := list.NewOptions(&model.Run{}, 1, "", nil)
	assert.Nil(t, err)

	runs, totalSize, nextPageToken, err := runStore.ListRuns(
		&model.FilterContext{ReferenceKey: &model.ReferenceKey{Type: model.ExperimentResourceType, ID: defaultFakeExpId}}, opts, false)
	runs[0] = runs[0].ToV2()
	assert.Nil(t, err)
	assert.Equal(t, 2, totalSize)
	assert.Equal(t, expectedFirstPageRuns, runs, "Unexpected Run listed")
	assert.NotEmpty(t, nextPageToken)

	opts, err = list.NewOptionsFromToken(nextPageToken, 1)
	assert.Nil(t, err)
	runs, totalSize, nextPageToken, err = runStore.ListRuns(
		&model.FilterContext{ReferenceKey: &model.ReferenceKey{Type: model.ExperimentResourceType, ID: defaultFakeExpId}}, opts, false)
	runs[0] = runs[0].ToV2()
	assert.Nil(t, err)
	assert.Equal(t, 2, totalSize)
	assert.Equal(t, expectedSecondPageRuns, runs, "Unexpected Run listed")
	assert.Empty(t, nextPageToken)
}

func TestListRuns_TotalSizeWithNoFilter(t *testing.T) {
	db, _, runStore := initializeRunStore()
	defer db.Close()

	opts, _ := list.NewOptions(&model.Run{}, 4, "", nil)

	// No filter
	runs, totalSize, _, err := runStore.ListRuns(&model.FilterContext{}, opts, false)
	assert.Nil(t, err)
	assert.Equal(t, 3, len(runs))
	assert.Equal(t, 3, totalSize)
}

func TestListRuns_TotalSizeWithFilter(t *testing.T) {
	db, _, runStore := initializeRunStore()
	defer db.Close()

	// Add a filter
	filterProto := &api.Filter{
		Predicates: []*api.Predicate{
			{
				Key:       "name",
				Operation: api.Predicate_IN,
				Value: &api.Predicate_StringValues_{
					StringValues: &api.Predicate_StringValues{
						Values: []string{"run1", "run3"},
					},
				},
			},
		},
	}
	newFilter, _ := filter.New(filterProto)
	opts, _ := list.NewOptions(&model.Run{}, 4, "", newFilter)
	runs, totalSize, _, err := runStore.ListRuns(&model.FilterContext{}, opts, false)
	assert.Nil(t, err)
	assert.Equal(t, 2, len(runs))
	assert.Equal(t, 2, totalSize)
}

func TestListRuns_SkipCount(t *testing.T) {
	db, _, runStore := initializeRunStore()
	defer db.Close()

	opts, _ := list.NewOptions(&model.Run{}, 4, "", nil)
	opts.SkipCount = true

	runs, totalSize, _, err := runStore.ListRuns(&model.FilterContext{}, opts, false)
	assert.Nil(t, err)
	assert.Equal(t, 3, len(runs))
	assert.Equal(t, -1, totalSize)
}

func TestListRuns_DoesNotSkipCountByDefault(t *testing.T) {
	db, _, runStore := initializeRunStore()
	defer db.Close()

	// SkipCount left unset (false), matching every caller before this option existed.
	opts, _ := list.NewOptions(&model.Run{}, 4, "", nil)

	runs, totalSize, _, err := runStore.ListRuns(&model.FilterContext{}, opts, false)
	assert.Nil(t, err)
	assert.Equal(t, 3, len(runs))
	assert.Equal(t, 3, totalSize)
}

func TestListRuns_Pagination_Descend(t *testing.T) {
	db, _, runStore := initializeRunStore()
	defer db.Close()

	expectedFirstPageRuns := []*model.Run{
		{
			UUID:         "2",
			ExperimentId: defaultFakeExpId,
			K8SName:      "run2",
			DisplayName:  "run2",
			Namespace:    "n2",
			StorageState: model.StorageStateAvailable,
			RunDetails: model.RunDetails{
				CreatedAtInSec:          2,
				ScheduledAtInSec:        2,
				Conditions:              "Succeeded",
				State:                   model.RuntimeStateSucceeded,
				WorkflowRuntimeManifest: "",
				StateHistory: []*model.RuntimeStatus{
					{
						UpdateTimeInSec: 2,
						State:           model.RuntimeStateSucceeded,
					},
				},
			},

			PipelineSpec: model.PipelineSpec{
				RuntimeConfig: model.RuntimeConfig{
					Parameters:   "[{\"name\":\"param2\",\"value\":\"world2\"}]",
					PipelineRoot: "gs://my-bucket/path/to/root/run2",
				},
			},
		},
	}
	expectedFirstPageRuns[0] = expectedFirstPageRuns[0].ToV2()
	expectedSecondPageRuns := []*model.Run{
		{
			UUID:         "1",
			ExperimentId: defaultFakeExpId,
			K8SName:      "run1",
			DisplayName:  "run1",
			Namespace:    "n1",
			StorageState: model.StorageStateAvailable,
			RunDetails: model.RunDetails{
				CreatedAtInSec:          1,
				ScheduledAtInSec:        1,
				Conditions:              "Running",
				State:                   model.RuntimeStateRunning,
				WorkflowRuntimeManifest: "",
				StateHistory: []*model.RuntimeStatus{
					{
						UpdateTimeInSec: 1,
						State:           model.RuntimeStateRunning,
					},
				},
			},

			PipelineSpec: model.PipelineSpec{
				RuntimeConfig: model.RuntimeConfig{
					Parameters:   "[{\"name\":\"param2\",\"value\":\"world1\"}]",
					PipelineRoot: "gs://my-bucket/path/to/root/run1",
				},
			},
		},
	}
	expectedSecondPageRuns[0] = expectedSecondPageRuns[0].ToV2()

	opts, err := list.NewOptions(&model.Run{}, 1, "id desc", nil)
	assert.Nil(t, err)
	runs, totalSize, nextPageToken, err := runStore.ListRuns(
		&model.FilterContext{ReferenceKey: &model.ReferenceKey{Type: model.ExperimentResourceType, ID: defaultFakeExpId}}, opts, false)
	for i, run := range runs {
		runs[i] = run.ToV2()
		fmt.Printf("%+v\n", run)
	}

	assert.Nil(t, err)
	assert.Equal(t, 2, totalSize)
	assert.Equal(t, expectedFirstPageRuns, runs, "Unexpected Run listed")
	assert.NotEmpty(t, nextPageToken)

	opts, err = list.NewOptionsFromToken(nextPageToken, 1)
	assert.Nil(t, err)
	runs, totalSize, nextPageToken, err = runStore.ListRuns(
		&model.FilterContext{ReferenceKey: &model.ReferenceKey{Type: model.ExperimentResourceType, ID: defaultFakeExpId}}, opts, false)
	runs[0] = runs[0].ToV2()
	assert.Nil(t, err)
	assert.Equal(t, 2, totalSize)
	assert.Equal(t, expectedSecondPageRuns, runs, "Unexpected Run listed")
	assert.Empty(t, nextPageToken)
}

func TestListRuns_Pagination_LessThanPageSize(t *testing.T) {
	db, _, runStore := initializeRunStore()
	defer db.Close()

	expectedRuns := []*model.Run{
		{
			UUID:         "1",
			ExperimentId: defaultFakeExpId,
			K8SName:      "run1",
			DisplayName:  "run1",
			Namespace:    "n1",

			StorageState: model.StorageStateAvailable,
			RunDetails: model.RunDetails{
				CreatedAtInSec:          1,
				ScheduledAtInSec:        1,
				State:                   model.RuntimeStateRunning,
				Conditions:              "Running",
				WorkflowRuntimeManifest: "",
				StateHistory: []*model.RuntimeStatus{
					{
						UpdateTimeInSec: 1,
						State:           model.RuntimeStateRunning,
					},
				},
			},

			PipelineSpec: model.PipelineSpec{
				RuntimeConfig: model.RuntimeConfig{
					Parameters:   "[{\"name\":\"param2\",\"value\":\"world1\"}]",
					PipelineRoot: "gs://my-bucket/path/to/root/run1",
				},
			},
		},
		{
			UUID:         "2",
			ExperimentId: defaultFakeExpId,
			K8SName:      "run2",
			DisplayName:  "run2",
			Namespace:    "n2",

			StorageState: model.StorageStateAvailable,
			RunDetails: model.RunDetails{
				CreatedAtInSec:          2,
				ScheduledAtInSec:        2,
				State:                   model.RuntimeStateSucceeded,
				Conditions:              "Succeeded",
				WorkflowRuntimeManifest: "",
				StateHistory: []*model.RuntimeStatus{
					{
						UpdateTimeInSec: 2,
						State:           model.RuntimeStateSucceeded,
					},
				},
			},

			PipelineSpec: model.PipelineSpec{
				RuntimeConfig: model.RuntimeConfig{
					Parameters:   "[{\"name\":\"param2\",\"value\":\"world2\"}]",
					PipelineRoot: "gs://my-bucket/path/to/root/run2",
				},
			},
		},
	}
	expectedRuns[0] = expectedRuns[0].ToV2()
	expectedRuns[1] = expectedRuns[1].ToV2()

	opts, err := list.NewOptions(&model.Run{}, 10, "", nil)
	assert.Nil(t, err)
	runs, totalSize, nextPageToken, err := runStore.ListRuns(
		&model.FilterContext{ReferenceKey: &model.ReferenceKey{Type: model.ExperimentResourceType, ID: defaultFakeExpId}}, opts, false)

	runs[0] = runs[0].ToV2()
	runs[1] = runs[1].ToV2()
	assert.Nil(t, err)
	assert.Equal(t, 2, totalSize)
	assert.Equal(t, expectedRuns, runs, "Unexpected Run listed")
	assert.Empty(t, nextPageToken)
}

func TestListRuns_Pagination_WithSortingOnRuntimeDetails(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	expStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	require.NoError(t, err)
	_, err = expStore.CreateExperiment(&model.Experiment{Name: "exp1"})
	require.Nil(t, err)
	runStore := NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect)

	// Insert three runs with manifests 'z', 'm', 'a'
	runs := []*model.Run{
		{
			UUID:         "100",
			ExperimentId: defaultFakeExpId,
			K8SName:      "run100",
			RunDetails: model.RunDetails{
				PipelineRuntimeManifest: "a",
				CreatedAtInSec:          1,
			},
		},
		{
			UUID:         "101",
			ExperimentId: defaultFakeExpId,
			K8SName:      "run101",
			RunDetails: model.RunDetails{
				PipelineRuntimeManifest: "m",
				CreatedAtInSec:          2,
			},
		},
		{
			UUID:         "102",
			ExperimentId: defaultFakeExpId,
			K8SName:      "run102",
			RunDetails: model.RunDetails{
				PipelineRuntimeManifest: "z",
				CreatedAtInSec:          3,
			},
		},
	}

	for _, r := range runs {
		r.StateHistory = []*model.RuntimeStatus{{UpdateTimeInSec: r.CreatedAtInSec, State: model.RuntimeStateSucceeded}}
		_, err := runStore.CreateRun(r)
		require.Nil(t, err)
	}

	opts, err := list.NewOptions(&model.Run{}, 1, "runtime_details desc", nil)
	require.Nil(t, err)

	// Page 1
	page1, _, token1, err := runStore.ListRuns(&model.FilterContext{}, opts, true)
	require.Nil(t, err)
	require.Len(t, page1, 1)
	assert.Equal(t, "102", page1[0].UUID)
	assert.Equal(t, model.LargeText("z"), page1[0].PipelineRuntimeManifest) // should project actual value
	assert.NotEmpty(t, token1)

	// Page 2
	opts, err = list.NewOptionsFromToken(token1, 1)
	require.Nil(t, err)

	page2, _, token2, err := runStore.ListRuns(&model.FilterContext{}, opts, true)
	require.Nil(t, err)
	require.Len(t, page2, 1)
	assert.Equal(t, "101", page2[0].UUID)
	assert.Equal(t, model.LargeText("m"), page2[0].PipelineRuntimeManifest)
	assert.NotEmpty(t, token2)

	// Page 3
	opts, err = list.NewOptionsFromToken(token2, 1)
	require.Nil(t, err)

	page3, _, token3, err := runStore.ListRuns(&model.FilterContext{}, opts, true)
	require.Nil(t, err)
	require.Len(t, page3, 1)
	assert.Equal(t, "100", page3[0].UUID)
	assert.Equal(t, model.LargeText("a"), page3[0].PipelineRuntimeManifest)
	assert.Empty(t, token3) // Last page should have empty token
}

func TestListRunsError(t *testing.T) {
	db, _, runStore := initializeRunStore()
	db.Close()

	opts, err := list.NewOptions(&model.Run{}, 1, "", nil)
	_, _, _, err = runStore.ListRuns(
		&model.FilterContext{ReferenceKey: &model.ReferenceKey{Type: model.ExperimentResourceType, ID: defaultFakeExpId}}, opts, false)
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode(),
		"Expected to throw an internal error")
}

func TestListRuns_QueryErrorReleasesConnection(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	db.SetMaxOpenConns(1)
	runStore := NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect)
	opts, err := list.NewOptions(&model.Run{}, 1, "", nil)
	require.NoError(t, err)
	// Fail the query after Begin succeeds, rather than failing to acquire a connection.
	_, err = db.Exec("DROP TABLE run_details")
	require.NoError(t, err)

	_, _, _, err = runStore.ListRuns(&model.FilterContext{}, opts, false)

	require.Error(t, err)
	assert.Zero(t, db.Stats().InUse, "a failed list query must release its transaction connection")
}

func TestGetRun(t *testing.T) {
	db, _, runStore := initializeRunStore()
	defer db.Close()

	expectedRun := &model.Run{
		UUID:         "1",
		ExperimentId: defaultFakeExpId,
		K8SName:      "run1",
		DisplayName:  "run1",
		Namespace:    "n1",
		StorageState: model.StorageStateAvailable,
		RunDetails: model.RunDetails{
			WorkflowRuntimeManifest: "",
			CreatedAtInSec:          1,
			ScheduledAtInSec:        1,
			Conditions:              "Running",
			State:                   model.RuntimeStateRunning,
			StateHistory: []*model.RuntimeStatus{
				{
					UpdateTimeInSec: 1,
					State:           model.RuntimeStateRunning,
				},
			},
		},

		PipelineSpec: model.PipelineSpec{
			RuntimeConfig: model.RuntimeConfig{
				Parameters:   "[{\"name\":\"param2\",\"value\":\"world1\"}]",
				PipelineRoot: "gs://my-bucket/path/to/root/run1",
			},
		},
	}

	runDetail, err := runStore.GetRun("1", false)
	assert.Nil(t, err)
	assert.Equal(t, expectedRun.ToV2(), runDetail.ToV2())
}

func TestFullRunReadsWithoutCacheProvenance(t *testing.T) {
	db, testDialect, _ := initializeRunStore()
	defer db.Close()
	_, err := db.Exec("ALTER TABLE tasks DROP COLUMN CachedTaskUUID")
	require.NoError(t, err)
	store := NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect)

	producer := "cached-producer"
	cached, err := store.taskStore.CreateTask(&model.Task{
		RunUUID: "3", Namespace: "n3", Name: "cache-hit",
		State: model.TaskStatus(api.PipelineTask_CACHED), CachedTaskUUID: &producer,
	})
	require.NoError(t, err)

	run, err := store.GetRun("3", true)
	require.NoError(t, err)
	require.Len(t, run.Tasks, 1)
	require.Equal(t, cached.UUID, run.Tasks[0].UUID)
	require.Equal(t, model.TaskStatus(api.PipelineTask_CACHED), run.Tasks[0].State)
	require.Nil(t, run.Tasks[0].CachedTaskUUID)

	opts, err := list.NewOptions(&model.Run{}, 4, "", nil)
	require.NoError(t, err)
	filter := &model.FilterContext{ReferenceKey: &model.ReferenceKey{
		Type: model.ExperimentResourceType, ID: defaultFakeExpIdTwo,
	}}
	runs, _, _, err := store.ListRuns(filter, opts, true)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	require.Equal(t, run.Tasks, runs[0].Tasks)

	_, err = db.Exec("ALTER TABLE tasks ADD COLUMN CachedTaskUUID varchar(191)")
	require.NoError(t, err)
	_, err = db.Exec("UPDATE tasks SET CachedTaskUUID = ? WHERE UUID = ?", producer, cached.UUID)
	require.NoError(t, err)
	store = NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect)
	task, err := store.taskStore.GetTask(cached.UUID)
	require.NoError(t, err)
	require.Equal(t, &producer, task.CachedTaskUUID)

	upgradedRun, err := store.GetRun("3", true)
	require.NoError(t, err)
	require.Equal(t, run.Tasks, upgradedRun.Tasks)
	upgradedRuns, _, _, err := store.ListRuns(filter, opts, true)
	require.NoError(t, err)
	require.Len(t, upgradedRuns, 1)
	require.Equal(t, run.Tasks, upgradedRuns[0].Tasks)
}

func TestGetRun_NotFoundError(t *testing.T) {
	db, _, runStore := initializeRunStore()
	defer db.Close()

	_, err := runStore.GetRun("notfound", false)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode(),
		"Expected not to find the run")
}

func TestGetRun_InternalError(t *testing.T) {
	db, _, runStore := initializeRunStore()
	db.Close()

	_, err := runStore.GetRun("1", false)
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode(),
		"Expected get run to return internal error")
}

func TestCreateAndUpdateRun_UpdateSuccess(t *testing.T) {
	db, _, runStore := initializeRunStore()
	defer db.Close()

	expectedRun := &model.Run{
		UUID:         "1",
		ExperimentId: defaultFakeExpId,
		K8SName:      "run1",
		DisplayName:  "run1",
		Namespace:    "n1",
		StorageState: model.StorageStateAvailable,
		RunDetails: model.RunDetails{
			CreatedAtInSec:          1,
			ScheduledAtInSec:        1,
			Conditions:              "Running",
			State:                   model.RuntimeStateRunning,
			WorkflowRuntimeManifest: "",
			StateHistory: []*model.RuntimeStatus{
				{
					UpdateTimeInSec: 1,
					State:           model.RuntimeStateRunning,
				},
			},
		},

		PipelineSpec: model.PipelineSpec{
			RuntimeConfig: model.RuntimeConfig{
				Parameters:   "[{\"name\":\"param2\",\"value\":\"world1\"}]",
				PipelineRoot: "gs://my-bucket/path/to/root/run1",
			},
		},
	}

	runDetail, err := runStore.GetRun("1", false)
	assert.Nil(t, err)
	assert.Equal(t, expectedRun.ToV2(), runDetail.ToV2())

	runDetail = &model.Run{
		UUID:         "1",
		StorageState: model.StorageStateAvailable,
		RunDetails: model.RunDetails{
			FinishedAtInSec:         100,
			WorkflowRuntimeManifest: "workflow1_done",
			Conditions:              "Succeeded",
			ScheduledAtInSec:        200, // This is will be ignored
			State:                   model.RuntimeStateSucceeded,
		},
	}

	err = runStore.UpdateRun(runDetail)
	assert.Nil(t, err)

	expectedRun = &model.Run{
		UUID:         "1",
		ExperimentId: defaultFakeExpId,
		K8SName:      "run1",
		DisplayName:  "run1",
		Namespace:    "n1",
		StorageState: model.StorageStateAvailable,
		RunDetails: model.RunDetails{
			CreatedAtInSec:          1,
			ScheduledAtInSec:        1,
			FinishedAtInSec:         100,
			Conditions:              "Succeeded",
			State:                   model.RuntimeStateSucceeded,
			WorkflowRuntimeManifest: "workflow1_done",
			StateHistory: []*model.RuntimeStatus{
				{
					UpdateTimeInSec: 4,
					State:           model.RuntimeStateSucceeded,
				},
			},
		},

		PipelineSpec: model.PipelineSpec{
			RuntimeConfig: model.RuntimeConfig{
				Parameters:   "[{\"name\":\"param2\",\"value\":\"world1\"}]",
				PipelineRoot: "gs://my-bucket/path/to/root/run1",
			},
		},
	}

	runDetail, err = runStore.GetRun("1", false)
	assert.Nil(t, err)
	assert.Equal(t, expectedRun.ToV2(), runDetail.ToV2())
}

func TestUpdateRunIfRuntimeManifestsUnchangedRejectsStaleManifest(t *testing.T) {
	db, _, runStore := initializeRunStore()
	defer db.Close()

	_, err := runStore.CreateRun(&model.Run{
		UUID:         "manifest-cas-run",
		ExperimentId: defaultFakeExpId,
		K8SName:      "manifest-cas-run",
		DisplayName:  "manifest-cas-run",
		Namespace:    "ns1",
		StorageState: model.StorageStateAvailable,
		RunDetails: model.RunDetails{
			CreatedAtInSec:          1,
			Conditions:              "Running",
			State:                   model.RuntimeStateRunning,
			WorkflowRuntimeManifest: "legacy-manifest",
		},
	})
	require.NoError(t, err)

	staleRun, err := runStore.GetRun("manifest-cas-run", true)
	require.NoError(t, err)
	currentRun, err := runStore.GetRun("manifest-cas-run", true)
	require.NoError(t, err)
	currentRun.WorkflowRuntimeManifest = "adopted-manifest"
	require.NoError(t, runStore.UpdateRun(currentRun))

	staleRun.WorkflowRuntimeManifest = "replacement-manifest"
	updated, err := runStore.UpdateRunIfRuntimeManifestsUnchanged(
		staleRun,
		"legacy-manifest",
		staleRun.PipelineRuntimeManifest,
	)
	require.NoError(t, err)
	assert.False(t, updated)
	persistedRun, err := runStore.GetRun("manifest-cas-run", true)
	require.NoError(t, err)
	assert.Equal(t, model.LargeText("adopted-manifest"), persistedRun.WorkflowRuntimeManifest)

	persistedRun.WorkflowRuntimeManifest = "next-manifest"
	updated, err = runStore.UpdateRunIfRuntimeManifestsUnchanged(
		persistedRun,
		"adopted-manifest",
		persistedRun.PipelineRuntimeManifest,
	)
	require.NoError(t, err)
	assert.True(t, updated)
	persistedRun, err = runStore.GetRun("manifest-cas-run", true)
	require.NoError(t, err)
	assert.Equal(t, model.LargeText("next-manifest"), persistedRun.WorkflowRuntimeManifest)
}

func TestUpdateRunIfRuntimeManifestsUnchangedRejectsRecreatedRun(t *testing.T) {
	db, _, runStore := initializeRunStore()
	defer db.Close()

	const runID = "runtime-manifest-aba-run"
	_, err := runStore.CreateRun(&model.Run{
		UUID:         runID,
		ExperimentId: defaultFakeExpId,
		K8SName:      "original-workflow",
		DisplayName:  "original-run",
		Namespace:    "ns1",
		StorageState: model.StorageStateAvailable,
		RunDetails: model.RunDetails{
			CreatedAtInSec:          1,
			Conditions:              "Pending",
			State:                   model.RuntimeStatePending,
			WorkflowRuntimeManifest: "",
			PipelineRuntimeManifest: "original-runtime-manifest",
		},
	})
	require.NoError(t, err)
	staleRun, err := runStore.GetRun(runID, true)
	require.NoError(t, err)

	require.NoError(t, runStore.DeleteRun(runID))
	_, err = runStore.CreateRun(&model.Run{
		UUID:         runID,
		ExperimentId: defaultFakeExpId,
		K8SName:      "replacement-workflow",
		DisplayName:  "replacement-run",
		Namespace:    "ns1",
		StorageState: model.StorageStateAvailable,
		RunDetails: model.RunDetails{
			CreatedAtInSec:          2,
			Conditions:              "Pending",
			State:                   model.RuntimeStatePending,
			WorkflowRuntimeManifest: "",
			PipelineRuntimeManifest: "replacement-runtime-manifest",
		},
	})
	require.NoError(t, err)
	replacementBeforeReport, err := runStore.GetRun(runID, true)
	require.NoError(t, err)

	staleRun.K8SName = "stale-terminal-workflow"
	staleRun.State = model.RuntimeStateSucceeded
	staleRun.Conditions = "Succeeded"
	staleRun.WorkflowRuntimeManifest = "stale-terminal-manifest"
	updated, err := runStore.UpdateRunIfRuntimeManifestsUnchanged(
		staleRun,
		"",
		"original-runtime-manifest",
	)
	require.NoError(t, err)
	assert.False(t, updated)

	replacementAfterReport, err := runStore.GetRun(runID, true)
	require.NoError(t, err)
	assert.Equal(t, replacementBeforeReport, replacementAfterReport)
}

func TestCreateAndUpdateRun_CreateSuccess(t *testing.T) {
	db, testDialect, runStore := initializeRunStore()
	defer db.Close()
	expStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	assert.Nil(t, err)
	expStore.CreateExperiment(&model.Experiment{Name: "exp1"})
	// Checking that the run is not yet in the DB
	_, err = runStore.GetRun("2000", false)
	assert.NotNil(t, err)

	runDetail := &model.Run{
		UUID:         "2000",
		ExperimentId: defaultFakeExpId,
		K8SName:      "MY_NAME",
		Namespace:    "MY_NAMESPACE",
		RunDetails: model.RunDetails{
			CreatedAtInSec:          11,
			Conditions:              "Running",
			State:                   model.RuntimeStateRunning,
			WorkflowRuntimeManifest: "workflow_runtime_spec",
		},
		PipelineSpec: model.PipelineSpec{
			WorkflowSpecManifest: "workflow_spec",
		},
	}

	err = runStore.UpdateRun(runDetail)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "Run 2000 not found")
	_, err = runStore.CreateRun(runDetail)
	assert.Nil(t, err)
	expectedRun := &model.Run{
		UUID:         "2000",
		ExperimentId: defaultFakeExpId,
		K8SName:      "MY_NAME",
		Namespace:    "MY_NAMESPACE",
		RunDetails: model.RunDetails{
			CreatedAtInSec:          11,
			Conditions:              "Running",
			State:                   model.RuntimeStateRunning,
			WorkflowRuntimeManifest: "workflow_runtime_spec",
			StateHistory: []*model.RuntimeStatus{
				{
					UpdateTimeInSec: 4,
					State:           model.RuntimeStateRunning,
				},
			},
		},
		PipelineSpec: model.PipelineSpec{
			WorkflowSpecManifest: "workflow_spec",
		},
		StorageState: model.StorageStateAvailable,
	}

	runDetail, err = runStore.GetRun("2000", false)
	assert.Nil(t, err)
	assert.Equal(t, expectedRun.ToV2(), runDetail.ToV2())
}

func TestCreateAndUpdateRun_UpdateNotFound(t *testing.T) {
	db, _, runStore := initializeRunStore()
	db.Close()

	run := &model.Run{
		RunDetails: model.RunDetails{
			WorkflowRuntimeManifest: "workflow1_done",
			Conditions:              "Succeeded",
			State:                   model.RuntimeStateSucceeded,
		},
	}
	_, err := runStore.CreateRun(run)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "Failed to store run")
	assert.Contains(t, err.Error(), "database is closed")
	err = runStore.UpdateRun(&model.Run{DisplayName: "Test display name"})
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "transaction creation failed")
}

func TestCreateOrUpdateRun_NoStorageStateValue(t *testing.T) {
	db, _, runStore := initializeRunStore()
	defer db.Close()

	runDetail := &model.Run{
		UUID:         "1000",
		K8SName:      "run1",
		ExperimentId: defaultFakeExpId,
		Namespace:    "n1",
		RunDetails: model.RunDetails{
			WorkflowRuntimeManifest: "",
			CreatedAtInSec:          1,
			ScheduledAtInSec:        1,
			Conditions:              "Running",
			State:                   model.RuntimeStateRunning,
		},
	}

	run, err := runStore.CreateRun(runDetail)
	assert.Nil(t, err)
	assert.Equal(t, model.StorageStateAvailable, run.StorageState)
}

func TestCreateOrUpdateRun_DuplicateUUID(t *testing.T) {
	db, _, runStore := initializeRunStore()
	defer db.Close()

	runDetail := &model.Run{
		UUID:         "1",
		ExperimentId: defaultFakeExpId,
		K8SName:      "run1",
		StorageState: "bad value",
		Namespace:    "n1",
		RunDetails: model.RunDetails{
			CreatedAtInSec:          1,
			ScheduledAtInSec:        1,
			Conditions:              "Running",
			WorkflowRuntimeManifest: "",
			State:                   model.RuntimeStateRunning,
		},
	}

	_, err := runStore.CreateRun(runDetail)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "UNIQUE constraint failed: run_details.UUID")
}

func TestUpdateRun_RunNotExist(t *testing.T) {
	db, _, runStore := initializeRunStore()
	defer db.Close()

	err := runStore.UpdateRun(&model.Run{UUID: "not-exist", RunDetails: model.RunDetails{State: model.RuntimeStateSucceeded}})
	assert.NotNil(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.NotFound))
	assert.Contains(t, err.Error(), "not found")
}

func TestUpdateRunFromWorkflow_RejectsTerminationRace(t *testing.T) {
	for _, test := range []struct {
		name                string
		terminateBeforeRead bool
		incomingState       model.RuntimeState
	}{
		{name: "termination after read with running report", incomingState: model.RuntimeStateRunning},
		{name: "termination after read with unspecified report", incomingState: model.RuntimeStateUnspecified},
		{name: "termination before read with running report", terminateBeforeRead: true, incomingState: model.RuntimeStateRunning},
		{name: "termination before read with unspecified report", terminateBeforeRead: true, incomingState: model.RuntimeStateUnspecified},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, _, runStore := initializeRunStore()
			defer db.Close()

			if test.terminateBeforeRead {
				require.NoError(t, runStore.TerminateRun("1"))
			}
			staleRun, err := runStore.GetRun("1", true)
			require.NoError(t, err)
			expectedState := staleRun.State
			expectedWorkflowRuntimeManifest := staleRun.WorkflowRuntimeManifest
			expectedPipelineRuntimeManifest := staleRun.PipelineRuntimeManifest
			originalHistory := append([]*model.RuntimeStatus(nil), staleRun.StateHistory...)
			if !test.terminateBeforeRead {
				require.NoError(t, runStore.TerminateRun("1"))
			}

			staleRun.State = test.incomingState
			staleRun.Conditions = string(test.incomingState.ToV2())
			staleRun.WorkflowRuntimeManifest = "stale-workflow"
			updated, err := runStore.UpdateRunFromWorkflow(
				staleRun,
				expectedState,
				expectedWorkflowRuntimeManifest,
				expectedPipelineRuntimeManifest,
			)
			require.NoError(t, err)
			assert.False(t, updated)
			assert.Equal(t, originalHistory, staleRun.StateHistory)

			persistedRun, err := runStore.GetRun("1", true)
			require.NoError(t, err)
			assert.Equal(t, model.RuntimeStateCancelling, persistedRun.State)
			assert.Equal(t, "Terminating", persistedRun.Conditions)
			assert.Equal(t, expectedWorkflowRuntimeManifest, persistedRun.WorkflowRuntimeManifest)
			require.Len(t, persistedRun.StateHistory, 2)
			assert.Equal(t, &model.RuntimeStatus{
				UpdateTimeInSec: 1,
				State:           model.RuntimeStateRunning,
			}, persistedRun.StateHistory[0])
			assert.Equal(t, model.RuntimeStateCancelling, persistedRun.StateHistory[1].State)
		})
	}
}

// A terminal report that loaded the run before TerminateRun committed passes
// the manifest preconditions, because termination changes neither manifest nor
// RetryGeneration. Its stale history must not erase the CANCELING entry.
func TestUpdateRunIfRuntimeManifestsUnchanged_KeepsConcurrentCancellationHistory(t *testing.T) {
	db, _, runStore := initializeRunStore()
	defer db.Close()

	staleRun, err := runStore.GetRun("1", true)
	require.NoError(t, err)
	require.Len(t, staleRun.StateHistory, 1)
	expectedWorkflowRuntimeManifest := staleRun.WorkflowRuntimeManifest
	expectedPipelineRuntimeManifest := staleRun.PipelineRuntimeManifest
	require.NoError(t, runStore.TerminateRun("1"))

	staleRun.State = model.RuntimeStateSucceeded
	staleRun.Conditions = string(model.RuntimeStateSucceeded.ToExecutionPhase())
	staleRun.WorkflowRuntimeManifest = "finished-workflow"
	updated, err := runStore.UpdateRunIfRuntimeManifestsUnchanged(
		staleRun,
		expectedWorkflowRuntimeManifest,
		expectedPipelineRuntimeManifest,
	)
	require.NoError(t, err)
	require.True(t, updated)

	persistedRun, err := runStore.GetRun("1", true)
	require.NoError(t, err)
	assert.Equal(t, model.RuntimeStateSucceeded, persistedRun.State)
	var states []model.RuntimeState
	for _, status := range persistedRun.StateHistory {
		states = append(states, status.State)
	}
	assert.Equal(t, []model.RuntimeState{
		model.RuntimeStateRunning,
		model.RuntimeStateCancelling,
		model.RuntimeStateSucceeded,
	}, states)
}

func TestUpdateRunFromWorkflow_MatchesLegacyStateRepresentations(t *testing.T) {
	for _, test := range []struct {
		name       string
		state      interface{}
		conditions string
	}{
		{name: "canonical state", state: "RUNNING", conditions: "Running"},
		{name: "mixed-case state", state: "rUnNiNg", conditions: "Running"},
		{name: "null state", state: nil, conditions: "rUnNiNg"},
		{name: "empty state", state: "", conditions: "Ready"},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, _, runStore := initializeRunStore()
			defer db.Close()

			_, err := db.Exec(
				"UPDATE run_details SET State = ?, Conditions = ? WHERE UUID = ?",
				test.state,
				test.conditions,
				"1",
			)
			require.NoError(t, err)

			reportedRun, err := runStore.GetRun("1", true)
			require.NoError(t, err)
			require.Equal(t, model.RuntimeStateRunning, reportedRun.State)
			expectedWorkflowRuntimeManifest := reportedRun.WorkflowRuntimeManifest
			expectedPipelineRuntimeManifest := reportedRun.PipelineRuntimeManifest
			reportedRun.Conditions = "Running"
			reportedRun.WorkflowRuntimeManifest = "fresh-workflow"

			updated, err := runStore.UpdateRunFromWorkflow(
				reportedRun,
				model.RuntimeStateRunning,
				expectedWorkflowRuntimeManifest,
				expectedPipelineRuntimeManifest,
			)
			require.NoError(t, err)
			require.True(t, updated)

			persistedRun, err := runStore.GetRun("1", true)
			require.NoError(t, err)
			assert.Equal(t, model.RuntimeStateRunning, persistedRun.State)
			assert.Equal(t, model.LargeText("fresh-workflow"), persistedRun.WorkflowRuntimeManifest)
		})
	}
}

func TestUpdateRunFromWorkflow_RejectsStaleRetryGeneration(t *testing.T) {
	db, _, runStore := initializeRunStore()
	defer db.Close()

	staleRun, err := runStore.GetRun("1", true)
	require.NoError(t, err)
	expectedWorkflowRuntimeManifest := staleRun.WorkflowRuntimeManifest
	expectedPipelineRuntimeManifest := staleRun.PipelineRuntimeManifest
	originalHistory := append([]*model.RuntimeStatus(nil), staleRun.StateHistory...)
	_, err = db.Exec("UPDATE run_details SET RetryGeneration = RetryGeneration + 1 WHERE UUID = ?", "1")
	require.NoError(t, err)

	staleRun.WorkflowRuntimeManifest = "stale-workflow"
	updated, err := runStore.UpdateRunFromWorkflow(
		staleRun,
		model.RuntimeStateRunning,
		expectedWorkflowRuntimeManifest,
		expectedPipelineRuntimeManifest,
	)
	require.NoError(t, err)
	assert.False(t, updated)
	assert.Equal(t, originalHistory, staleRun.StateHistory)

	persistedRun, err := runStore.GetRun("1", true)
	require.NoError(t, err)
	assert.Equal(t, int64(1), persistedRun.RetryGeneration)
	assert.Equal(t, expectedWorkflowRuntimeManifest, persistedRun.WorkflowRuntimeManifest)
}

func TestTerminateRun(t *testing.T) {
	db, _, runStore := initializeRunStore()
	defer db.Close()

	err := runStore.TerminateRun("1")
	assert.Nil(t, err)
	err = runStore.TerminateRun("1")
	assert.Nil(t, err, "terminating an already-canceling run should be idempotent")

	expectedRun := &model.Run{
		UUID:         "1",
		ExperimentId: defaultFakeExpId,
		K8SName:      "run1",
		DisplayName:  "run1",
		Namespace:    "n1",
		StorageState: model.StorageStateAvailable,
		RunDetails: model.RunDetails{
			CreatedAtInSec:          1,
			ScheduledAtInSec:        1,
			Conditions:              "Terminating",
			WorkflowRuntimeManifest: "",
			State:                   model.RuntimeStateCancelling,
			StateHistory: []*model.RuntimeStatus{
				{
					UpdateTimeInSec: 1,
					State:           model.RuntimeStateRunning,
				},
				{
					UpdateTimeInSec: 4,
					State:           model.RuntimeStateCancelling,
				},
			},
		},

		PipelineSpec: model.PipelineSpec{
			RuntimeConfig: model.RuntimeConfig{
				Parameters:   "[{\"name\":\"param2\",\"value\":\"world1\"}]",
				PipelineRoot: "gs://my-bucket/path/to/root/run1",
			},
		},
	}

	runDetail, err := runStore.GetRun("1", false)
	assert.Nil(t, err)
	assert.Equal(t, expectedRun.ToV2(), runDetail.ToV2())
}

func TestTerminateRun_AppendsCancelingToStateHistory(t *testing.T) {
	db, _, runStore := initializeRunStore()
	defer db.Close()

	require.NoError(t, runStore.TerminateRun("1"))
	run, err := runStore.GetRun("1", false)
	require.NoError(t, err)
	require.Len(t, run.StateHistory, 2)
	assert.Equal(t, &model.RuntimeStatus{UpdateTimeInSec: 1, State: model.RuntimeStateRunning}, run.StateHistory[0])
	assert.Equal(t, model.RuntimeStateCancelling, run.StateHistory[1].State)
	assert.Positive(t, run.StateHistory[1].UpdateTimeInSec)

	require.NoError(t, runStore.TerminateRun("1"))
	run, err = runStore.GetRun("1", false)
	require.NoError(t, err)
	assert.Len(t, run.StateHistory, 2, "terminating an already-canceling run should not add another entry")
}

func TestTerminateRun_EmptyStateHistory(t *testing.T) {
	db, _, runStore := initializeRunStore()
	defer db.Close()
	_, err := db.Exec("UPDATE run_details SET StateHistory = NULL WHERE UUID = ?", "1")
	require.NoError(t, err)

	require.NoError(t, runStore.TerminateRun("1"))
	run, err := runStore.GetRun("1", false)
	require.NoError(t, err)
	require.Len(t, run.StateHistory, 1)
	assert.Equal(t, model.RuntimeStateCancelling, run.StateHistory[0].State)
}

func TestRunStateHistory_StoredErrorIsReadable(t *testing.T) {
	db, _, runStore := initializeRunStore()
	defer db.Close()
	// A rollback can leave both a legacy empty error and newer status fields in one history.
	_, err := db.Exec(
		"UPDATE run_details SET StateHistory = ? WHERE UUID = ?",
		`[{"State":"FAILED","Error":{}},{"UpdateTimeInSec":1,"State":"RUNNING","Attempt":2}]`, "1")
	require.NoError(t, err)
	expectedStateHistory := []*model.RuntimeStatus{
		{State: model.RuntimeStateFailed},
		{UpdateTimeInSec: 1, State: model.RuntimeStateRunning},
	}

	run, err := runStore.GetRun("1", false)
	require.NoError(t, err)
	assert.Equal(t, expectedStateHistory, run.StateHistory)

	opts, err := list.NewOptions(&model.Run{}, 10, "", nil)
	require.NoError(t, err)
	runs, _, _, err := runStore.ListRuns(&model.FilterContext{}, opts, false)
	require.NoError(t, err)
	assert.Len(t, runs, 3)

	require.NoError(t, runStore.TerminateRun("1"))
	run, err = runStore.GetRun("1", false)
	require.NoError(t, err)
	require.Len(t, run.StateHistory, 3)
	assert.Equal(t, model.RuntimeStateCancelling, run.StateHistory[2].State)
}

func TestCreateRun_StoredStateHistoryErrorRoundTrips(t *testing.T) {
	db, _, runStore := initializeRunStore()
	defer db.Close()

	_, err := runStore.CreateRun(&model.Run{
		UUID:         "4",
		ExperimentId: defaultFakeExpId,
		K8SName:      "run4",
		DisplayName:  "run4",
		Namespace:    "n4",
		StorageState: model.StorageStateAvailable,
		RunDetails: model.RunDetails{
			CreatedAtInSec: 4,
			State:          model.RuntimeStateFailed,
			StateHistory: []*model.RuntimeStatus{
				{UpdateTimeInSec: 4, State: model.RuntimeStateFailed, Error: status.Error(codes.FailedPrecondition, "stored failure")},
			},
		},
	})
	require.NoError(t, err)

	run, err := runStore.GetRun("4", false)
	require.NoError(t, err)
	require.Len(t, run.StateHistory, 1)
	assert.Equal(t, model.RuntimeStateFailed, run.StateHistory[0].State)
	saved := status.Convert(run.StateHistory[0].Error)
	require.NotNil(t, saved)
	assert.Equal(t, codes.FailedPrecondition, saved.Code())
	assert.Equal(t, "stored failure", saved.Message())
}

func TestTerminateRun_FinishedRunKeepsStateHistory(t *testing.T) {
	db, _, runStore := initializeRunStore()
	defer db.Close()
	before, err := runStore.GetRun("2", false)
	require.NoError(t, err)

	require.Error(t, runStore.TerminateRun("2"))
	after, err := runStore.GetRun("2", false)
	require.NoError(t, err)
	assert.Equal(t, before.StateHistory, after.StateHistory)
	assert.Equal(t, before.State, after.State)
}

func TestTerminateRun_LegacyStateRepresentations(t *testing.T) {
	for _, test := range []struct {
		name       string
		state      interface{}
		conditions string
	}{
		{name: "mixed-case state", state: "rUnNiNg", conditions: "Running"},
		{name: "null state", state: nil, conditions: "rUnNiNg"},
		{name: "empty state", state: "", conditions: "Ready"},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, _, runStore := initializeRunStore()
			defer db.Close()

			_, err := db.Exec(
				"UPDATE run_details SET State = ?, Conditions = ? WHERE UUID = ?",
				test.state,
				test.conditions,
				"1",
			)
			require.NoError(t, err)

			require.NoError(t, runStore.TerminateRun("1"))
			persistedRun, err := runStore.GetRun("1", true)
			require.NoError(t, err)
			assert.Equal(t, model.RuntimeStateCancelling, persistedRun.State)
			assert.Equal(t, "Terminating", persistedRun.Conditions)
		})
	}
}

func TestTerminateRun_RunDoesNotExist(t *testing.T) {
	db, _, runStore := initializeRunStore()
	defer db.Close()

	err := runStore.TerminateRun("does-not-exist")
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "Row not found")
}

func TestTerminateRun_RunHasAlreadyFinished(t *testing.T) {
	db, _, runStore := initializeRunStore()
	defer db.Close()

	err := runStore.TerminateRun("2")
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "Row not found")
}

func TestArchiveRun(t *testing.T) {
	db, testDialect, runStore := initializeRunStore()
	defer db.Close()
	seedLegacyResourceReferences(t, db, testDialect, &model.ResourceReference{
		ResourceUUID: "1", ResourceType: model.RunResourceType,
		ReferenceUUID: defaultFakeExpId, ReferenceType: model.ExperimentResourceType,
		Relationship: model.OwnerRelationship,
	})
	resourceReferenceStore := NewResourceReferenceStore(db, nil, testDialect)
	// Check resource reference exists
	r, err := resourceReferenceStore.GetResourceReference("1", model.RunResourceType, model.ExperimentResourceType)
	assert.Nil(t, err)
	assert.Equal(t, r.ReferenceUUID, defaultFakeExpId)

	// Archive run
	err = runStore.ArchiveRun("1")
	assert.Nil(t, err)
	run, getRunErr := runStore.GetRun("1", false)
	assert.Nil(t, getRunErr)
	assert.Equal(t, run.StorageState, model.StorageStateArchived)

	// Check resource reference wasn't deleted
	_, err = resourceReferenceStore.GetResourceReference("1", model.RunResourceType, model.ExperimentResourceType)
	assert.Nil(t, err)
}

func TestArchiveRun_InternalError(t *testing.T) {
	db, _, runStore := initializeRunStore()
	defer db.Close()

	db.Close()

	err := runStore.ArchiveRun("1")
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode(),
		"Expected archive run to return internal error")
}

func TestUnarchiveRun(t *testing.T) {
	db, testDialect, runStore := initializeRunStore()
	defer db.Close()
	seedLegacyResourceReferences(t, db, testDialect, &model.ResourceReference{
		ResourceUUID: "1", ResourceType: model.RunResourceType,
		ReferenceUUID: defaultFakeExpId, ReferenceType: model.ExperimentResourceType,
		Relationship: model.OwnerRelationship,
	})
	resourceReferenceStore := NewResourceReferenceStore(db, nil, testDialect)
	// Check resource reference exists
	r, err := resourceReferenceStore.GetResourceReference("1", model.RunResourceType, model.ExperimentResourceType)
	assert.Nil(t, err)
	assert.Equal(t, r.ReferenceUUID, defaultFakeExpId)

	// Archive run
	err = runStore.ArchiveRun("1")
	assert.Nil(t, err)
	run, getRunErr := runStore.GetRun("1", false)
	assert.Nil(t, getRunErr)
	assert.Equal(t, run.StorageState, model.StorageStateArchived)

	// Unarchive it back
	err = runStore.UnarchiveRun("1")
	assert.Nil(t, err)
	run, getRunErr = runStore.GetRun("1", false)
	assert.Nil(t, getRunErr)
	assert.Equal(t, run.StorageState, model.StorageStateAvailable)

	// Check resource reference wasn't deleted
	_, err = resourceReferenceStore.GetResourceReference("1", model.RunResourceType, model.ExperimentResourceType)
	assert.Nil(t, err)
}

func TestUnarchiveRun_InternalError(t *testing.T) {
	db, _, runStore := initializeRunStore()
	defer db.Close()

	db.Close()

	err := runStore.UnarchiveRun("1")
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode(),
		"Expected unarchive run to return internal error")
}

func TestArchiveRun_IncludedInRunList(t *testing.T) {
	db, _, runStore := initializeRunStore()
	defer db.Close()

	// Archive run
	err := runStore.ArchiveRun("1")
	assert.Nil(t, err)
	run, getRunErr := runStore.GetRun("1", false)
	assert.Nil(t, getRunErr)
	assert.Equal(t, run.StorageState, model.StorageStateArchived)

	expectedRuns := []*model.Run{
		{
			UUID:         "1",
			ExperimentId: defaultFakeExpId,
			K8SName:      "run1",
			DisplayName:  "run1",
			Namespace:    "n1",
			StorageState: model.StorageStateArchived,

			RunDetails: model.RunDetails{
				CreatedAtInSec:          1,
				ArchivedAtInSec:         4,
				ScheduledAtInSec:        1,
				Conditions:              "Running",
				State:                   model.RuntimeStateRunning,
				WorkflowRuntimeManifest: "",
				StateHistory: []*model.RuntimeStatus{
					{
						UpdateTimeInSec: 1,
						State:           model.RuntimeStateRunning,
					},
				},
			},

			PipelineSpec: model.PipelineSpec{
				RuntimeConfig: model.RuntimeConfig{
					Parameters:   "[{\"name\":\"param2\",\"value\":\"world1\"}]",
					PipelineRoot: "gs://my-bucket/path/to/root/run1",
				},
			},
		},
	}
	expectedRuns[0] = expectedRuns[0].ToV2()
	opts, err := list.NewOptions(&model.Run{}, 1, "", nil)
	runs, totalSize, nextPageToken, err := runStore.ListRuns(
		&model.FilterContext{ReferenceKey: &model.ReferenceKey{Type: model.ExperimentResourceType, ID: defaultFakeExpId}}, opts, false)
	runs[0] = runs[0].ToV2()
	assert.Nil(t, err)
	assert.Equal(t, 2, totalSize)
	assert.Equal(t, expectedRuns, runs)
	assert.NotEmpty(t, nextPageToken)
}

func TestDeleteRun(t *testing.T) {
	db, testDialect, runStore := initializeRunStore()
	defer db.Close()
	seedLegacyResourceReferences(t, db, testDialect, &model.ResourceReference{
		ResourceUUID: "1", ResourceType: model.RunResourceType,
		ReferenceUUID: defaultFakeExpId, ReferenceType: model.ExperimentResourceType,
		Relationship: model.OwnerRelationship,
	})
	resourceReferenceStore := NewResourceReferenceStore(db, nil, testDialect)
	// Check resource reference exists
	r, err := resourceReferenceStore.GetResourceReference("1", model.RunResourceType, model.ExperimentResourceType)
	assert.Nil(t, err)
	assert.Equal(t, r.ReferenceUUID, defaultFakeExpId)

	// Delete run
	err = runStore.DeleteRun("1")
	assert.Nil(t, err)
	_, err = runStore.GetRun("1", false)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "Run 1 not found")

	// Check resource reference deleted
	_, err = resourceReferenceStore.GetResourceReference("1", model.RunResourceType, model.ExperimentResourceType)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestDeleteRun_InternalError(t *testing.T) {
	db, _, runStore := initializeRunStore()
	db.Close()

	err := runStore.DeleteRun("1")
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode(),
		"Expected delete run to return internal error")
}

func TestDeleteRun_CleansUpTasksAndMetrics(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	expStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	require.NoError(t, err)
	expStore.CreateExperiment(&model.Experiment{Name: "exp1"})
	runStore := NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect)
	taskStore := NewTaskStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpIdTwo, nil), testDialect)

	run := &model.Run{
		UUID:         defaultFakeRunId,
		ExperimentId: defaultFakeExpId,
		K8SName:      "run1",
		DisplayName:  "run1",
		Namespace:    "ns1",
		StorageState: model.StorageStateAvailable,
		RunDetails: model.RunDetails{
			CreatedAtInSec:  1,
			FinishedAtInSec: 100,
			State:           model.RuntimeStateSucceeded,
			Conditions:      "Succeeded",
		},
	}
	runStore.CreateRun(run)

	_, err = db.Exec("INSERT INTO run_metrics (RunUUID, NodeID, Name, NumberValue, Format, Payload) VALUES (?, ?, ?, ?, ?, ?)", defaultFakeRunId, "node1", "accuracy", 0.95, "RAW", "{}")
	require.NoError(t, err)

	_, err = taskStore.CreateTask(&model.Task{
		Namespace:        "ns1",
		RunUUID:          defaultFakeRunId,
		Fingerprint:      "delete-run-task",
		State:            1,
		StateHistory:     model.JSONSlice{},
		InputParameters:  model.JSONSlice{},
		OutputParameters: model.JSONSlice{},
		TypeAttrs:        model.JSONData{},
	})
	require.NoError(t, err)

	// Lightweight reads count native tasks; full reads hydrate their columns.
	lightweight, err := runStore.GetRun(defaultFakeRunId, false)
	require.NoError(t, err)
	assert.Equal(t, 1, lightweight.TaskCount)
	assert.Empty(t, lightweight.Tasks)
	hydrated, err := runStore.GetRun(defaultFakeRunId, true)
	require.NoError(t, err)
	require.Len(t, hydrated.Tasks, 1)
	assert.Equal(t, "delete-run-task", hydrated.Tasks[0].Fingerprint)

	opts, err := list.NewOptions(&model.Run{}, 10, "", nil)
	require.NoError(t, err)
	listed, _, _, err := runStore.ListRuns(&model.FilterContext{}, opts, true)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.Len(t, listed[0].Tasks, 1)
	assert.Equal(t, "delete-run-task", listed[0].Tasks[0].Fingerprint)

	// Verify rows exist before deletion.
	var metricCount int
	err = db.QueryRow("SELECT COUNT(*) FROM run_metrics WHERE RunUUID = ?", defaultFakeRunId).Scan(&metricCount)
	require.Nil(t, err)
	assert.Equal(t, 1, metricCount)

	var taskCount int
	err = db.QueryRow("SELECT COUNT(*) FROM tasks WHERE RunUUID = ?", defaultFakeRunId).Scan(&taskCount)
	require.Nil(t, err)
	assert.Equal(t, 1, taskCount)

	// Delete the run.
	err = runStore.DeleteRun(defaultFakeRunId)
	assert.Nil(t, err)

	// Verify all dependent rows are gone.
	err = db.QueryRow("SELECT COUNT(*) FROM run_metrics WHERE RunUUID = ?", defaultFakeRunId).Scan(&metricCount)
	require.Nil(t, err)
	assert.Equal(t, 0, metricCount)

	err = db.QueryRow("SELECT COUNT(*) FROM tasks WHERE RunUUID = ?", defaultFakeRunId).Scan(&taskCount)
	require.Nil(t, err)
	assert.Equal(t, 0, taskCount)

	_, err = runStore.GetRun(defaultFakeRunId, false)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestParseRuntimeConfig(t *testing.T) {
	expectedRuntimeConfig := model.RuntimeConfig{
		Parameters:   `[{"name":"param2","value":"world1"}]`,
		PipelineRoot: "gs://my-bucket/path/to/root/run1",
	}
	parametersNullString := sql.NullString{
		Valid:  true,
		String: `[{"name":"param2","value":"world1"}]`,
	}
	pipelineRootNullString := sql.NullString{
		Valid:  true,
		String: "gs://my-bucket/path/to/root/run1",
	}
	actualRuntimeConfig := parseRuntimeConfig(parametersNullString, pipelineRootNullString, sql.NullBool{})
	assert.Equal(t, expectedRuntimeConfig, actualRuntimeConfig)
}

// enable_caching is nullable: NULL (unset) must not be read back as false.
func TestRunAndJobStoreEnableCaching(t *testing.T) {
	for i, enableCaching := range []*bool{nil, util.BoolPointer(false), util.BoolPointer(true)} {
		db, testDialect, runStore := initializeRunStore()
		id := fmt.Sprintf("enable-caching-%d", i)
		_, err := runStore.CreateRun(&model.Run{
			UUID: id, ExperimentId: defaultFakeExpId, K8SName: id, DisplayName: id,
			StorageState: model.StorageStateAvailable, Namespace: "n1",
			RunDetails:   model.RunDetails{CreatedAtInSec: 1, ScheduledAtInSec: 1, State: model.RuntimeStatePending},
			PipelineSpec: model.PipelineSpec{RuntimeConfig: model.RuntimeConfig{EnableCaching: enableCaching}},
		})
		require.NoError(t, err)
		run, err := runStore.GetRun(id, false)
		require.NoError(t, err)
		assert.Equal(t, enableCaching, run.EnableCaching, "GetRun")
		runs, _, _, err := runStore.ListRuns(&model.FilterContext{}, list.EmptyOptions(), false)
		require.NoError(t, err)
		found := false
		for _, listed := range runs {
			if listed.UUID == id {
				found = true
				assert.Equal(t, enableCaching, listed.EnableCaching, "ListRuns")
			}
		}
		assert.True(t, found)

		jobStore := NewJobStore(db, util.NewFakeTimeForEpoch(), nil, testDialect)
		_, err = jobStore.CreateJob(&model.Job{
			UUID: id, DisplayName: id, K8SName: id, Namespace: "n1", Enabled: true, ExperimentId: defaultFakeExpId,
			PipelineSpec: model.PipelineSpec{PipelineId: "p1", RuntimeConfig: model.RuntimeConfig{EnableCaching: enableCaching}},
		})
		require.NoError(t, err)
		job, err := jobStore.GetJob(id)
		require.NoError(t, err)
		assert.Equal(t, enableCaching, job.EnableCaching, "GetJob")
		db.Close()
	}
}

func TestParseResourceReferences(t *testing.T) {
	expectedResourceReferences := []*model.ResourceReference{
		{
			ResourceUUID: "2", ResourceType: model.RunResourceType,
			ReferenceUUID: defaultFakeExpId, ReferenceName: "e1",
			ReferenceType: model.ExperimentResourceType, Relationship: model.CreatorRelationship,
		},
	}
	resourceReferencesBytes, _ := json.Marshal(expectedResourceReferences)
	resourceReferencesString := string(resourceReferencesBytes)
	resourceReferencesNullString := sql.NullString{
		Valid:  true,
		String: resourceReferencesString,
	}
	actualResourceReferences, err := parseResourceReferences(resourceReferencesNullString)
	assert.Nil(t, err)
	assert.Equal(t, expectedResourceReferences, actualResourceReferences)
}

func TestRunAPIFieldMap(t *testing.T) {
	for _, modelField := range (&model.Run{}).APIToModelFieldMap() {
		assert.Contains(t, runColumns, modelField)
	}
}

// TestBuildSelectRunsQuery_PgxPlaceholder verifies that buildSelectRunsQuery
// produces well-formed $N placeholders for the pgx dialect, with no bare ?
// and no duplicate numbering.
//
// This test encodes three invariants of the squirrel placeholder contract:
//  1. No bare ? in the final SQL (Dollar conversion covers all sub-queries,
//     including those nested via FromSelect inside addMetricsResourceReferencesAndTasks).
//  2. $N numbers are globally sequential with no gaps or duplicates. If any
//     sub-builder inside addMetricsResourceReferencesAndTasks used Dollar format
//     prematurely, its own ?s would become $1,$2 before the outer scan runs,
//     producing duplicate $1 in the final SQL — caught here by exact string match.
//  3. args length == max N, and each arg value is in the correct position
//     (caught by exact args slice match).
//
// Background: squirrel's aliasExpr.ToSql() (used by FromSelect) calls each
// sub-builder's own ToSql() independently. The inner builder applies its own
// PlaceholderFormat before handing the SQL string to the outer builder. This
// means all sub-builders MUST use Question format (a no-op), leaving a single
// unified Dollar replacement to the outermost caller. sq.SelectBuilder couples
// query structure with placeholder format (squirrel design limitation), so
// addMetricsResourceReferencesAndTasks() enforces this contract at its entry
// by overwriting whatever format the caller passed in.
//
// Why not an integration test? Existing CI tests run against SQLite, which uses
// Question format and never exercises the pgx Dollar path. This unit test is the
// only gate that catches placeholder bugs before they reach a real PostgreSQL
// instance. See the integration test conversation for the pgx end-to-end layer.
func TestBuildSelectRunsQuery_PgxPlaceholder(t *testing.T) {
	// Use initializeRunStore to get a fully wired store (SQLite DB + time/UUID fakes),
	// then swap its dialect to pgx. buildSelectRunsQuery only generates SQL — it does
	// not execute — so the underlying SQLite connection is never used in this test.
	db, _, runStore := initializeRunStore()
	defer db.Close()
	runStore.dbDialect = dialect.NewDBDialect("pgx")

	filterContext := &model.FilterContext{
		ReferenceKey: &model.ReferenceKey{
			Type: model.ExperimentResourceType,
			ID:   "exp-123",
		},
	}
	// "created_at" maps to the SQL column "CreatedAtInSec" via Run.APIToModelFieldMap.
	opts, err := list.NewOptions(&model.Run{}, 10, "created_at desc", nil)
	assert.Nil(t, err)

	sqlStr, args, err := runStore.buildSelectRunsQuery(false, opts, filterContext, nil)
	assert.Nil(t, err)

	// Invariant 1 & 2: exact SQL match catches both bare ? (Dollar conversion missed
	// a sub-query) and duplicate $1 (a sub-builder used Dollar format prematurely,
	// causing its own ?s to be numbered before the outer scan runs).
	// The only bind parameter is ExperimentUUID = $1; all other clauses are literal SQL.
	//
	// The query uses the paginate-then-aggregate pattern: a lightweight paging
	// subquery (UUID + sort key, ORDER BY + LIMIT) is the innermost layer, and
	// the refs/tasks/metrics aggregation runs only over the paged rows. The
	// outer ORDER BY re-sorts the final result without LIMIT (already applied).
	expectedSQL := `SELECT "UUID", "ExperimentUUID", "DisplayName", "Name", "StorageState", "Namespace", "ServiceAccount", "Description", "CreatedAtInSec", "ScheduledAtInSec", "FinishedAtInSec", "Conditions", "PipelineId", "PipelineVersionId", "PipelineName", "PipelineSpecManifest", "WorkflowSpecManifest", "Parameters", "RuntimeParameters", "PipelineRoot", "EnableCaching", "PipelineRuntimeManifest", "WorkflowRuntimeManifest", "JobUUID", "State", "StateHistory", "PluginsInput", "PluginsOutput", "PipelineContextId", "PipelineRunContextId", "RetryGeneration", "RetryClaimedAtInSec", "ArchivedAtInSec", "ImportedFrom", "ImportDigest", "refs" FROM (SELECT rd."UUID", rd."ExperimentUUID", rd."DisplayName", rd."Name", rd."StorageState", rd."Namespace", rd."ServiceAccount", rd."Description", rd."CreatedAtInSec", rd."ScheduledAtInSec", rd."FinishedAtInSec", rd."Conditions", ` + effectiveRunPipelineID(runStore.dbDialect.QuoteIdentifier, "rd") + ` AS "PipelineId", rd."PipelineVersionId", rd."PipelineName", rd."PipelineSpecManifest", rd."WorkflowSpecManifest", rd."Parameters", rd."RuntimeParameters", rd."PipelineRoot", rd."EnableCaching", rd."PipelineRuntimeManifest", rd."WorkflowRuntimeManifest", rd."JobUUID", rd."State", rd."StateHistory", rd."PluginsInput", rd."PluginsOutput", rd."PipelineContextId", rd."PipelineRunContextId", rd."RetryGeneration", rd."RetryClaimedAtInSec", rd."ArchivedAtInSec", rd."ImportedFrom", rd."ImportDigest", withrefs."refs" FROM (SELECT filtered."UUID", '[' || COALESCE(string_agg(rr."Payload", ','), '') || ']' AS "refs" FROM (SELECT "UUID", "CreatedAtInSec" FROM (SELECT "UUID", "ExperimentUUID", "DisplayName", "Name", "StorageState", "Namespace", "ServiceAccount", "Description", "CreatedAtInSec", "ScheduledAtInSec", "FinishedAtInSec", "Conditions", "PipelineId", "PipelineVersionId", "PipelineName", "PipelineSpecManifest", "WorkflowSpecManifest", "Parameters", "RuntimeParameters", "PipelineRoot", "EnableCaching", '' AS PipelineRuntimeManifest, '' AS WorkflowRuntimeManifest, "JobUUID", "State", "StateHistory", "PluginsInput", "PluginsOutput", "PipelineContextId", "PipelineRunContextId", "RetryGeneration", "RetryClaimedAtInSec", "ArchivedAtInSec", "ImportedFrom", "ImportDigest" FROM "run_details" WHERE "ExperimentUUID" = $1) AS filtered ORDER BY ("CreatedAtInSec" IS NULL) ASC, "CreatedAtInSec" DESC, "UUID" DESC LIMIT 11) AS filtered LEFT JOIN "resource_references" AS rr ON rr."ResourceType"='Run' AND filtered."UUID"=rr."ResourceUUID" GROUP BY filtered."UUID") AS withrefs JOIN "run_details" AS rd ON withrefs."UUID"=rd."UUID") AS final ORDER BY ("CreatedAtInSec" IS NULL) ASC, "CreatedAtInSec" DESC, "UUID" DESC`
	assert.Equal(t, expectedSQL, sqlStr,
		"SQL must use $N placeholders (not ?) and $1 must appear exactly once for ExperimentUUID")

	// Invariant 3: args length == max N (here 1), and each value is in the correct
	// position. If squirrel appended args in the wrong order or emitted extra args
	// from a sub-builder, this exact match will fail.
	assert.Equal(t, []interface{}{"exp-123"}, args,
		"args must contain exactly the ExperimentUUID bind value at position 0 ($1)")
}

func TestGetRunByRecurringRunIdAndDisplayName(t *testing.T) {
	db, _, runStore := initializeRunStore()
	defer db.Close()

	// Create the run without RecurringRunId to avoid the resource-reference FK
	// check, then patch JobUUID directly so the column is set as the query expects.
	runWithRecurring := &model.Run{
		UUID:         "recurring-run-uuid",
		DisplayName:  "scheduled-run-trigger-1",
		K8SName:      "scheduled-run-k8s",
		Namespace:    "n1",
		StorageState: model.StorageStateAvailable,
		ExperimentId: defaultFakeExpId,
		RunDetails: model.RunDetails{
			CreatedAtInSec: 10,
			State:          model.RuntimeStatePending,
		},
	}
	_, err := runStore.CreateRun(runWithRecurring)
	assert.Nil(t, err)
	_, err = db.Exec(`UPDATE run_details SET JobUUID = ? WHERE UUID = ?`, "job-uuid-1", "recurring-run-uuid")
	assert.Nil(t, err)

	tests := []struct {
		name           string
		recurringRunID string
		displayName    string
		wantUUID       string
	}{
		{
			name:           "found with matching recurring run id and display name",
			recurringRunID: "job-uuid-1",
			displayName:    "scheduled-run-trigger-1",
			wantUUID:       "recurring-run-uuid",
		},
		{
			name:           "not found when recurring run id does not match",
			recurringRunID: "different-job-uuid",
			displayName:    "scheduled-run-trigger-1",
			wantUUID:       "",
		},
		{
			name:           "not found when display name does not match",
			recurringRunID: "job-uuid-1",
			displayName:    "different-display-name",
			wantUUID:       "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			uuid, err := runStore.GetRunByRecurringRunIDAndDisplayName(tt.recurringRunID, tt.displayName)
			assert.Nil(t, err)
			assert.Equal(t, tt.wantUUID, uuid)
		})
	}
}

func TestCreateRunWithPluginsFields(t *testing.T) {
	const runUUID = "plugins-run-1"
	db, _, runStore := initializeRunStore()
	defer func() { require.NoError(t, db.Close()) }()

	run := &model.Run{
		UUID:         runUUID,
		ExperimentId: defaultFakeExpId,
		K8SName:      "plugins-run",
		DisplayName:  "plugins-run",
		Namespace:    "n1",
		StorageState: model.StorageStateAvailable,
		RunDetails: model.RunDetails{
			CreatedAtInSec:          100,
			Conditions:              "Running",
			State:                   model.RuntimeStateRunning,
			WorkflowRuntimeManifest: "",
			PluginsInputString:      testLargeTextPtr(`{"mlflow":{"experiment_name":"my-exp"}}`),
			PluginsOutputString:     testLargeTextPtr(`{"mlflow":{"entries":{"root_run_id":{"value":"abc123"}},"state":"PLUGIN_SUCCEEDED","stateMessage":"ok"}}`),
		},
	}
	_, err := runStore.CreateRun(run)
	require.NoError(t, err)

	got, err := runStore.GetRun(runUUID, true)
	require.NoError(t, err)
	require.NotNil(t, got.PluginsInputString)
	assert.Equal(t, model.LargeText(`{"mlflow":{"experiment_name":"my-exp"}}`), *got.PluginsInputString)
	require.NotNil(t, got.PluginsOutputString)
	assert.Equal(t, model.LargeText(`{"mlflow":{"entries":{"root_run_id":{"value":"abc123"}},"state":"PLUGIN_SUCCEEDED","stateMessage":"ok"}}`), *got.PluginsOutputString)
}

func TestCreateRunWithEmptyPluginsFieldsWritesNull(t *testing.T) {
	const runUUID = "empty-plugins-1"
	db, _, runStore := initializeRunStore()
	defer func() { require.NoError(t, db.Close()) }()

	run := &model.Run{
		UUID:         runUUID,
		ExperimentId: defaultFakeExpId,
		K8SName:      "empty-plugins-run",
		DisplayName:  "empty-plugins-run",
		Namespace:    "n1",
		StorageState: model.StorageStateAvailable,
		RunDetails: model.RunDetails{
			CreatedAtInSec:          100,
			Conditions:              "Running",
			State:                   model.RuntimeStateRunning,
			WorkflowRuntimeManifest: "",
		},
	}
	_, err := runStore.CreateRun(run)
	require.NoError(t, err)

	got, err := runStore.GetRun(runUUID, true)
	require.NoError(t, err)
	assert.Nil(t, got.PluginsInputString, "nil plugins_input should round-trip as nil")
	assert.Nil(t, got.PluginsOutputString, "nil plugins_output should round-trip as nil")

	// Verify at the DB level that the columns are NULL, not empty strings.
	var pluginsInput, pluginsOutput sql.NullString
	row := db.QueryRow("SELECT PluginsInput, PluginsOutput FROM run_details WHERE UUID = ?", runUUID)
	err = row.Scan(&pluginsInput, &pluginsOutput)
	require.NoError(t, err)
	assert.False(t, pluginsInput.Valid, "PluginsInput column should be NULL, not empty string")
	assert.False(t, pluginsOutput.Valid, "PluginsOutput column should be NULL, not empty string")
}

func TestUpdateRunPreservesPluginsFields(t *testing.T) {
	const runUUID = "preserve-plugins-1"
	db, _, runStore := initializeRunStore()
	defer func() { require.NoError(t, db.Close()) }()

	run := &model.Run{
		UUID:         runUUID,
		ExperimentId: defaultFakeExpId,
		K8SName:      "preserve-run",
		DisplayName:  "preserve-run",
		Namespace:    "n1",
		StorageState: model.StorageStateAvailable,
		RunDetails: model.RunDetails{
			CreatedAtInSec:          100,
			Conditions:              "Running",
			State:                   model.RuntimeStateRunning,
			WorkflowRuntimeManifest: "",
			PluginsInputString:      testLargeTextPtr(`{"mlflow":{"experiment_name":"preserved"}}`),
			PluginsOutputString:     testLargeTextPtr(`{"mlflow":{"state":"PLUGIN_RUNNING"}}`),
		},
	}
	_, err := runStore.CreateRun(run)
	require.NoError(t, err)

	run.State = model.RuntimeStateSucceeded
	run.Conditions = "Succeeded"
	err = runStore.UpdateRun(run)
	require.NoError(t, err)

	got, err := runStore.GetRun(runUUID, true)
	require.NoError(t, err)
	require.NotNil(t, got.PluginsInputString)
	assert.Equal(t, model.LargeText(`{"mlflow":{"experiment_name":"preserved"}}`), *got.PluginsInputString)
	require.NotNil(t, got.PluginsOutputString)
	assert.Equal(t, model.LargeText(`{"mlflow":{"state":"PLUGIN_RUNNING"}}`), *got.PluginsOutputString)
	assert.Equal(t, model.RuntimeStateSucceeded, got.State)
}

func TestUpdateRunPluginsOutputOnly(t *testing.T) {
	const runUUID = "plugins-output-only-1"
	db, _, runStore := initializeRunStore()
	defer func() { require.NoError(t, db.Close()) }()

	run := &model.Run{
		UUID:         runUUID,
		ExperimentId: defaultFakeExpId,
		K8SName:      "plugins-output-run",
		DisplayName:  "plugins-output-run",
		Namespace:    "n1",
		StorageState: model.StorageStateAvailable,
		RunDetails: model.RunDetails{
			CreatedAtInSec:          100,
			Conditions:              "Running",
			State:                   model.RuntimeStateRunning,
			WorkflowRuntimeManifest: "original-manifest",
			PluginsInputString:      testLargeTextPtr(`{"mlflow":{"experiment_name":"my-exp"}}`),
			PluginsOutputString:     testLargeTextPtr(`{"mlflow":{"state":"PLUGIN_RUNNING"}}`),
		},
	}
	_, err := runStore.CreateRun(run)
	require.NoError(t, err)

	updatedOutput := testLargeTextPtr(`{"mlflow":{"state":"PLUGIN_SUCCEEDED","stateMessage":""}}`)
	err = runStore.UpdateRunPluginsOutput(runUUID, updatedOutput)
	require.NoError(t, err)

	got, err := runStore.GetRun(runUUID, true)
	require.NoError(t, err)

	assert.Equal(t, model.RuntimeStateRunning, got.State)
	assert.Equal(t, "Running", got.Conditions)
	assert.Equal(t, model.LargeText("original-manifest"), got.WorkflowRuntimeManifest)

	require.NotNil(t, got.PluginsInputString)
	assert.Equal(t, model.LargeText(`{"mlflow":{"experiment_name":"my-exp"}}`), *got.PluginsInputString)

	require.NotNil(t, got.PluginsOutputString)
	assert.Equal(t, model.LargeText(`{"mlflow":{"state":"PLUGIN_SUCCEEDED","stateMessage":""}}`), *got.PluginsOutputString)
}

func TestUpdateRunPluginsOutputNotFound(t *testing.T) {
	db, _, runStore := initializeRunStore()
	defer func() { require.NoError(t, db.Close()) }()

	output := testLargeTextPtr(`{"mlflow":{"state":"PLUGIN_FAILED"}}`)
	err := runStore.UpdateRunPluginsOutput("non-existent-run-id", output)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestListRunsReturnsPluginsFields(t *testing.T) {
	const runName = "list-run"
	db, _, runStore := initializeRunStore()
	defer func() { require.NoError(t, db.Close()) }()

	run := &model.Run{
		UUID:         "list-plugins-1",
		ExperimentId: defaultFakeExpId,
		K8SName:      runName,
		DisplayName:  runName,
		Namespace:    "n1",
		StorageState: model.StorageStateAvailable,
		RunDetails: model.RunDetails{
			CreatedAtInSec:          200,
			Conditions:              "Running",
			State:                   model.RuntimeStateRunning,
			WorkflowRuntimeManifest: "",
			PluginsInputString:      testLargeTextPtr(`{"mlflow":{"experiment_name":"list-exp"}}`),
			PluginsOutputString:     testLargeTextPtr(`{"mlflow":{"state":"PLUGIN_RUNNING"}}`),
		},
	}
	_, err := runStore.CreateRun(run)
	require.NoError(t, err)

	filterProto := &api.Filter{
		Predicates: []*api.Predicate{
			{
				Key:       "name",
				Operation: api.Predicate_EQUALS,
				Value:     &api.Predicate_StringValue{StringValue: runName},
			},
		},
	}
	newFilter, err := filter.New(filterProto)
	require.NoError(t, err)
	opts, err := list.NewOptions(&model.Run{}, 10, "id", newFilter)
	require.NoError(t, err)
	runs, _, _, err := runStore.ListRuns(&model.FilterContext{}, opts, false)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	require.NotNil(t, runs[0].PluginsInputString)
	assert.Equal(t, model.LargeText(`{"mlflow":{"experiment_name":"list-exp"}}`), *runs[0].PluginsInputString)
	require.NotNil(t, runs[0].PluginsOutputString)
	assert.Equal(t, model.LargeText(`{"mlflow":{"state":"PLUGIN_RUNNING"}}`), *runs[0].PluginsOutputString)
}

func TestArchiveExpiredRuns_ArchivesTerminalRunsPastCutoff(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	expStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	require.NoError(t, err)
	expStore.CreateExperiment(&model.Experiment{Name: "exp1"})
	runStore := NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect)

	// Run that finished 100 seconds ago (epoch=100) with terminal state SUCCEEDED.
	succeededRun := &model.Run{
		UUID:         "run-succeeded",
		ExperimentId: defaultFakeExpId,
		K8SName:      "run-succeeded",
		DisplayName:  "run-succeeded",
		Namespace:    "ns1",
		StorageState: model.StorageStateAvailable,
		RunDetails: model.RunDetails{
			CreatedAtInSec:  1,
			FinishedAtInSec: 100,
			State:           model.RuntimeStateSucceeded,
			Conditions:      "Succeeded",
		},
	}
	// Run that finished 200 seconds ago with terminal state FAILED.
	failedRun := &model.Run{
		UUID:         "run-failed",
		ExperimentId: defaultFakeExpId,
		K8SName:      "run-failed",
		DisplayName:  "run-failed",
		Namespace:    "ns1",
		StorageState: model.StorageStateAvailable,
		RunDetails: model.RunDetails{
			CreatedAtInSec:  1,
			FinishedAtInSec: 200,
			State:           model.RuntimeStateFailed,
			Conditions:      "Failed",
		},
	}
	// Run that is still RUNNING — should NOT be archived.
	runningRun := &model.Run{
		UUID:         "run-running",
		ExperimentId: defaultFakeExpId,
		K8SName:      "run-running",
		DisplayName:  "run-running",
		Namespace:    "ns1",
		StorageState: model.StorageStateAvailable,
		RunDetails: model.RunDetails{
			CreatedAtInSec: 1,
			State:          model.RuntimeStateRunning,
			Conditions:     "Running",
		},
	}

	runStore.CreateRun(succeededRun)
	runStore.CreateRun(failedRun)
	runStore.CreateRun(runningRun)

	// Cutoff at epoch 300 — both terminal runs finished before 300.
	archived, err := runStore.ArchiveExpiredRuns(300, 100)
	assert.Nil(t, err)
	assert.Equal(t, int64(2), archived)

	// Verify the two terminal runs are now ARCHIVED.
	run, err := runStore.GetRun("run-succeeded", false)
	assert.Nil(t, err)
	assert.Equal(t, model.StorageStateArchived, run.StorageState)

	run, err = runStore.GetRun("run-failed", false)
	assert.Nil(t, err)
	assert.Equal(t, model.StorageStateArchived, run.StorageState)

	// Verify the running run is still AVAILABLE.
	run, err = runStore.GetRun("run-running", false)
	assert.Nil(t, err)
	assert.Equal(t, model.StorageStateAvailable, run.StorageState)
}

func TestArchiveExpiredRuns_NoCandidates(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	expStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	require.NoError(t, err)
	expStore.CreateExperiment(&model.Experiment{Name: "exp1"})
	runStore := NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect)

	// Run that finished AFTER the cutoff — should NOT be archived.
	recentRun := &model.Run{
		UUID:         "run-recent",
		ExperimentId: defaultFakeExpId,
		K8SName:      "run-recent",
		DisplayName:  "run-recent",
		Namespace:    "ns1",
		StorageState: model.StorageStateAvailable,
		RunDetails: model.RunDetails{
			CreatedAtInSec:  1,
			FinishedAtInSec: 500,
			State:           model.RuntimeStateSucceeded,
			Conditions:      "Succeeded",
		},
	}
	runStore.CreateRun(recentRun)

	// Cutoff at epoch 300 — run finished at 500 so it's not expired.
	archived, err := runStore.ArchiveExpiredRuns(300, 100)
	assert.Nil(t, err)
	assert.Equal(t, int64(0), archived)

	run, err := runStore.GetRun("run-recent", false)
	assert.Nil(t, err)
	assert.Equal(t, model.StorageStateAvailable, run.StorageState)
}

func TestArchiveExpiredRuns_RespectsAlreadyArchived(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	expStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	require.NoError(t, err)
	expStore.CreateExperiment(&model.Experiment{Name: "exp1"})
	runStore := NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect)

	// Already archived run — should NOT be re-archived (no-op).
	archivedRun := &model.Run{
		UUID:         "run-already-archived",
		ExperimentId: defaultFakeExpId,
		K8SName:      "run-already-archived",
		DisplayName:  "run-already-archived",
		Namespace:    "ns1",
		StorageState: model.StorageStateArchived,
		RunDetails: model.RunDetails{
			CreatedAtInSec:  1,
			FinishedAtInSec: 100,
			State:           model.RuntimeStateSucceeded,
			Conditions:      "Succeeded",
		},
	}
	runStore.CreateRun(archivedRun)

	archived, err := runStore.ArchiveExpiredRuns(300, 100)
	assert.Nil(t, err)
	assert.Equal(t, int64(0), archived)
}

func TestArchiveExpiredRuns_BatchSizeLimitsResults(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	expStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	require.NoError(t, err)
	expStore.CreateExperiment(&model.Experiment{Name: "exp1"})
	runStore := NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect)

	// Create 3 expired terminal runs.
	for i := 1; i <= 3; i++ {
		runStore.CreateRun(&model.Run{
			UUID:         fmt.Sprintf("run-batch-%d", i),
			ExperimentId: defaultFakeExpId,
			K8SName:      fmt.Sprintf("run-batch-%d", i),
			DisplayName:  fmt.Sprintf("run-batch-%d", i),
			Namespace:    "ns1",
			StorageState: model.StorageStateAvailable,
			RunDetails: model.RunDetails{
				CreatedAtInSec:  1,
				FinishedAtInSec: int64(i * 10),
				State:           model.RuntimeStateSucceeded,
				Conditions:      "Succeeded",
			},
		})
	}

	// Batch size 2 — only 2 should be archived.
	archived, err := runStore.ArchiveExpiredRuns(300, 2)
	assert.Nil(t, err)
	assert.Equal(t, int64(2), archived)
}

func TestDeleteExpiredArchivedRuns_DeletesArchivedRunsAndDependentTables(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	expStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	require.NoError(t, err)
	expStore.CreateExperiment(&model.Experiment{Name: "exp1"})
	runStore := NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect)
	taskStore := NewTaskStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpIdTwo, nil), testDialect)

	// Create an archived run that finished in the past.
	archivedRun := &model.Run{
		UUID:         "run-to-delete",
		ExperimentId: defaultFakeExpId,
		K8SName:      "run-to-delete",
		DisplayName:  "run-to-delete",
		Namespace:    "ns1",
		StorageState: model.StorageStateArchived,
		RunDetails: model.RunDetails{
			CreatedAtInSec:  1,
			FinishedAtInSec: 100,
			State:           model.RuntimeStateSucceeded,
			Conditions:      "Succeeded",
		},
	}
	runStore.CreateRun(archivedRun)

	// Seed run_metrics.
	_, err = db.Exec("INSERT INTO run_metrics (RunUUID, NodeID, Name, NumberValue, Format, Payload) VALUES (?, ?, ?, ?, ?, ?)", "run-to-delete", "node1", "accuracy", 0.95, "RAW", "{}")
	require.NoError(t, err)

	// Seed a task row.
	taskStore.CreateTask(&model.Task{
		Namespace:        "ns1",
		RunUUID:          "run-to-delete",
		Fingerprint:      "gc-delete-task",
		State:            1,
		StateHistory:     model.JSONSlice{},
		InputParameters:  model.JSONSlice{},
		OutputParameters: model.JSONSlice{},
		TypeAttrs:        model.JSONData{},
	})

	// Also create a run that should NOT be deleted (available, not archived).
	survivorRun := &model.Run{
		UUID:         "run-survivor",
		ExperimentId: defaultFakeExpId,
		K8SName:      "run-survivor",
		DisplayName:  "run-survivor",
		Namespace:    "ns1",
		StorageState: model.StorageStateAvailable,
		RunDetails: model.RunDetails{
			CreatedAtInSec:  1,
			FinishedAtInSec: 100,
			State:           model.RuntimeStateSucceeded,
			Conditions:      "Succeeded",
		},
	}
	runStore.CreateRun(survivorRun)

	// Delete archived runs with cutoff at 300.
	deleted, err := runStore.DeleteExpiredArchivedRuns(300, 100)
	assert.Nil(t, err)
	assert.Equal(t, int64(1), deleted)

	// Verify the archived run is deleted.
	_, err = runStore.GetRun("run-to-delete", false)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "not found")

	// Verify the survivor run still exists.
	run, err := runStore.GetRun("run-survivor", false)
	assert.Nil(t, err)
	assert.Equal(t, "run-survivor", run.UUID)

	// Verify task rows for the deleted run are gone.
	var taskCount int
	row := db.QueryRow("SELECT COUNT(*) FROM tasks WHERE RunUUID = ?", "run-to-delete")
	err = row.Scan(&taskCount)
	assert.Nil(t, err)
	assert.Equal(t, 0, taskCount)

	// Verify run_metrics rows for the deleted run are gone.
	var metricCount int
	row = db.QueryRow("SELECT COUNT(*) FROM run_metrics WHERE RunUUID = ?", "run-to-delete")
	err = row.Scan(&metricCount)
	assert.Nil(t, err)
	assert.Equal(t, 0, metricCount)
}

// Retention can reach KFP runtime runs on a server reconfigured for Argo
// Workflows. Those still holding something are kept.
func TestDeleteExpiredArchivedRuns_KeepsWhatTheKFPRuntimeStillHolds(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	expStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	require.NoError(t, err)
	expStore.CreateExperiment(&model.Experiment{Name: "exp1"})
	runStore := NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect)
	archived := func(uuid string) *model.Run {
		return &model.Run{
			UUID: uuid, ExperimentId: defaultFakeExpId, K8SName: uuid, DisplayName: uuid, Namespace: "ns1",
			StorageState: model.StorageStateArchived,
			RunDetails:   model.RunDetails{CreatedAtInSec: 1, FinishedAtInSec: 100, State: model.RuntimeStateSucceeded, Conditions: "Succeeded"},
		}
	}
	_, err = runStore.CreateRun(archived("argo-run"))
	require.NoError(t, err)
	for _, uuid := range []string{"settled", "has-attempt", "has-workspace"} {
		_, err = runStore.CreateRuntimeRun(archived(uuid), "")
		require.NoError(t, err)
	}
	_, err = db.Exec("INSERT INTO runtime_tasks (TaskUUID, RunUUID, State, RetryCount) VALUES (?, ?, ?, ?)", "task-1", "has-attempt", "Running", 0)
	require.NoError(t, err)
	_, err = db.Exec("UPDATE runtime_runs SET WorkspaceReference = ? WHERE RunUUID = ?", `{"hostPath":"/w"}`, "has-workspace")
	require.NoError(t, err)

	deleted, err := runStore.DeleteExpiredArchivedRuns(200, 100)
	require.NoError(t, err)
	assert.Equal(t, int64(2), deleted, "the Argo run and the settled run of the runtime")

	remaining := func(table, column string) []string {
		rows, err := db.Query("SELECT " + column + " FROM " + table + " ORDER BY " + column)
		require.NoError(t, err)
		defer rows.Close()
		var found []string
		for rows.Next() {
			var value string
			require.NoError(t, rows.Scan(&value))
			found = append(found, value)
		}
		return found
	}
	assert.Equal(t, []string{"has-attempt", "has-workspace"}, remaining("run_details", "UUID"), "a run was deleted while the runtime still held something for it")
	assert.Equal(t, []string{"has-attempt", "has-workspace"}, remaining("runtime_runs", "RunUUID"), "the settled run's runtime record goes with it, and no other")

	// Once the runtime has released them, they go like the others.
	_, err = db.Exec("DELETE FROM runtime_tasks")
	require.NoError(t, err)
	_, err = db.Exec("UPDATE runtime_runs SET WorkspaceReference = NULL")
	require.NoError(t, err)
	deleted, err = runStore.DeleteExpiredArchivedRuns(200, 100)
	require.NoError(t, err)
	assert.Equal(t, int64(2), deleted)
	assert.Empty(t, remaining("runtime_runs", "RunUUID"))
}

// A database that never ran the KFP runtime has no tables for it, until another
// server enables the runtime.
func TestDeleteExpiredArchivedRuns_WithoutRuntimeTables(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	for _, table := range []string{"runtime_runs", "runtime_tasks"} {
		_, err := db.Exec("DROP TABLE " + table)
		require.NoError(t, err)
	}
	expStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	require.NoError(t, err)
	_, err = expStore.CreateExperiment(&model.Experiment{Name: "exp1"})
	require.NoError(t, err)
	orm, err := gorm.Open(sqlite.New(sqlite.Config{Conn: db}), &gorm.Config{})
	require.NoError(t, err)
	runStore := NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect).WithRuntimeTablesIn(NewRuntimeStore(orm))
	archived := func(uuid string) *model.Run {
		return &model.Run{
			UUID: uuid, ExperimentId: defaultFakeExpId, K8SName: uuid, DisplayName: uuid, Namespace: "ns1",
			StorageState: model.StorageStateArchived,
			RunDetails:   model.RunDetails{CreatedAtInSec: 1, FinishedAtInSec: 100, State: model.RuntimeStateSucceeded, Conditions: "Succeeded"},
		}
	}
	_, err = runStore.CreateRun(archived("argo-run"))
	require.NoError(t, err)
	deleted, err := runStore.DeleteExpiredArchivedRuns(200, 100)
	require.NoError(t, err)
	assert.Equal(t, int64(1), deleted)

	require.NoError(t, orm.AutoMigrate(model.RuntimeModels()...))
	_, err = runStore.CreateRuntimeRun(archived("has-workspace"), "")
	require.NoError(t, err)
	_, err = db.Exec("UPDATE runtime_runs SET WorkspaceReference = ? WHERE RunUUID = ?", `{"hostPath":"/w"}`, "has-workspace")
	require.NoError(t, err)
	deleted, err = runStore.DeleteExpiredArchivedRuns(200, 100)
	require.NoError(t, err)
	assert.Zero(t, deleted, "a run was deleted while the runtime still held its workspace")
}

// Kept runs must not fill the batch and block later ones.
func TestDeleteExpiredArchivedRuns_RunsTheKFPRuntimeHoldsDoNotFillTheBatch(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	expStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	require.NoError(t, err)
	expStore.CreateExperiment(&model.Experiment{Name: "exp1"})
	runStore := NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect)
	archived := func(uuid string, finishedAt int64) *model.Run {
		return &model.Run{
			UUID: uuid, ExperimentId: defaultFakeExpId, K8SName: uuid, DisplayName: uuid, Namespace: "ns1",
			StorageState: model.StorageStateArchived,
			RunDetails:   model.RunDetails{CreatedAtInSec: 1, FinishedAtInSec: finishedAt, State: model.RuntimeStateSucceeded, Conditions: "Succeeded"},
		}
	}
	// The two oldest are held, one by a workspace and one by an attempt.
	_, err = runStore.CreateRuntimeRun(archived("has-workspace", 10), "")
	require.NoError(t, err)
	_, err = runStore.CreateRuntimeRun(archived("has-attempt", 20), "")
	require.NoError(t, err)
	_, err = db.Exec("UPDATE runtime_runs SET WorkspaceReference = ? WHERE RunUUID = ?", `{"hostPath":"/w"}`, "has-workspace")
	require.NoError(t, err)
	_, err = db.Exec("INSERT INTO runtime_tasks (TaskUUID, RunUUID, State, RetryCount) VALUES (?, ?, ?, ?)", "task-1", "has-attempt", "Running", 0)
	require.NoError(t, err)
	_, err = runStore.CreateRun(archived("argo-run-1", 100))
	require.NoError(t, err)
	_, err = runStore.CreateRun(archived("argo-run-2", 110))
	require.NoError(t, err)

	for _, pass := range []string{"first", "second"} {
		deleted, err := runStore.DeleteExpiredArchivedRuns(200, 1)
		require.NoError(t, err)
		assert.Equal(t, int64(1), deleted, "the %s pass must reach a run behind those that are kept", pass)
	}
	deleted, err := runStore.DeleteExpiredArchivedRuns(200, 1)
	require.NoError(t, err)
	assert.Zero(t, deleted)

	rows, err := db.Query("SELECT UUID FROM run_details ORDER BY UUID")
	require.NoError(t, err)
	defer rows.Close()
	var remaining []string
	for rows.Next() {
		var uuid string
		require.NoError(t, rows.Scan(&uuid))
		remaining = append(remaining, uuid)
	}
	assert.Equal(t, []string{"has-attempt", "has-workspace"}, remaining)
}

func TestDeleteExpiredArchivedRuns_NoCandidates(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	expStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	require.NoError(t, err)
	expStore.CreateExperiment(&model.Experiment{Name: "exp1"})
	runStore := NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect)

	// Create an available (non-archived) run — should not be deleted.
	runStore.CreateRun(&model.Run{
		UUID:         "run-available",
		ExperimentId: defaultFakeExpId,
		K8SName:      "run-available",
		DisplayName:  "run-available",
		Namespace:    "ns1",
		StorageState: model.StorageStateAvailable,
		RunDetails: model.RunDetails{
			CreatedAtInSec:  1,
			FinishedAtInSec: 100,
			State:           model.RuntimeStateSucceeded,
			Conditions:      "Succeeded",
		},
	})

	deleted, err := runStore.DeleteExpiredArchivedRuns(300, 100)
	assert.Nil(t, err)
	assert.Equal(t, int64(0), deleted)

	// Verify run still exists.
	run, err := runStore.GetRun("run-available", false)
	assert.Nil(t, err)
	assert.Equal(t, "run-available", run.UUID)
}

func TestDeleteExpiredArchivedRuns_DoesNotDeleteRecentArchived(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	expStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	require.NoError(t, err)
	expStore.CreateExperiment(&model.Experiment{Name: "exp1"})
	runStore := NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect)

	// Archived run that finished AFTER the cutoff.
	runStore.CreateRun(&model.Run{
		UUID:         "run-recent-archived",
		ExperimentId: defaultFakeExpId,
		K8SName:      "run-recent-archived",
		DisplayName:  "run-recent-archived",
		Namespace:    "ns1",
		StorageState: model.StorageStateArchived,
		RunDetails: model.RunDetails{
			CreatedAtInSec:  1,
			FinishedAtInSec: 500,
			State:           model.RuntimeStateSucceeded,
			Conditions:      "Succeeded",
		},
	})

	// Cutoff at 300 — run finished at 500, so it's not expired yet.
	deleted, err := runStore.DeleteExpiredArchivedRuns(300, 100)
	assert.Nil(t, err)
	assert.Equal(t, int64(0), deleted)

	run, err := runStore.GetRun("run-recent-archived", false)
	assert.Nil(t, err)
	assert.Equal(t, model.StorageStateArchived, run.StorageState)
}

func TestDeleteExpiredArchivedRuns_IncludesLegacyDisabledState(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	expStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	require.NoError(t, err)
	expStore.CreateExperiment(&model.Experiment{Name: "exp1"})
	runStore := NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect)

	// Create with a valid state first (CreateRun validates StorageState).
	runStore.CreateRun(&model.Run{
		UUID:         "run-legacy-disabled",
		ExperimentId: defaultFakeExpId,
		K8SName:      "run-legacy-disabled",
		DisplayName:  "run-legacy-disabled",
		Namespace:    "ns1",
		StorageState: model.StorageStateArchived,
		RunDetails: model.RunDetails{
			CreatedAtInSec:  1,
			FinishedAtInSec: 100,
			State:           model.RuntimeStateSucceeded,
			Conditions:      "Succeeded",
		},
	})

	// Simulate legacy v1 row by raw-updating StorageState to "DISABLED".
	_, err = db.Exec(`UPDATE run_details SET StorageState = ? WHERE UUID = ?`, model.LegacyStateDisabled, "run-legacy-disabled")
	require.Nil(t, err)

	// Cutoff at 200 — run finished at 100, so it is expired.
	deleted, err := runStore.DeleteExpiredArchivedRuns(200, 100)
	assert.Nil(t, err)
	assert.Equal(t, int64(1), deleted)

	_, err = runStore.GetRun("run-legacy-disabled", false)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "not found")
}

// Regression test for B1: RetryGeneration must be read back from the database
// by GetRun so that UpdateRun's WHERE clause matches the bumped value.
// Without this fix, GetRun always returns RetryGeneration=0 and UpdateRun
// silently matches zero rows, permanently sticking the run.
func TestClaimRunForRetry_GetRunReadsRetryGeneration(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	expStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	require.NoError(t, err)
	expStore.CreateExperiment(&model.Experiment{Name: "exp1"})
	runStore := NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect)

	// Create a terminal run.
	_, err = runStore.CreateRun(&model.Run{
		UUID:         "run-retry-gen",
		ExperimentId: defaultFakeExpId,
		K8SName:      "run-retry-gen",
		DisplayName:  "run-retry-gen",
		Namespace:    "ns1",
		StorageState: model.StorageStateAvailable,
		RunDetails: model.RunDetails{
			CreatedAtInSec:          1,
			FinishedAtInSec:         100,
			State:                   model.RuntimeStateSucceeded,
			Conditions:              "Succeeded",
			WorkflowRuntimeManifest: "wf1",
		},
	})
	require.Nil(t, err)

	// Claim the run for retry. This bumps RetryGeneration to 1 in the DB.
	_, _, _, claimGeneration, claimErr := runStore.ClaimRunForRetry("run-retry-gen", false)
	require.Nil(t, claimErr)
	assert.Equal(t, int64(1), claimGeneration)

	// GetRun must read back the bumped RetryGeneration from the DB.
	run, getErr := runStore.GetRun("run-retry-gen", false)
	require.Nil(t, getErr)
	assert.Equal(t, int64(1), run.RetryGeneration)
	assert.True(t, run.RetryClaimedAtInSec > 0, "RetryClaimedAtInSec should be set by ClaimRunForRetry")

	// UpdateRun with the correct generation must succeed (not ResourceNotFoundError).
	run.State = model.RuntimeStateRunning
	run.Conditions = "Running"
	run.WorkflowRuntimeManifest = "wf2"
	updateErr := runStore.UpdateRun(run)
	assert.Nil(t, updateErr, "UpdateRun should succeed when RetryGeneration matches the DB value")

	// Verify the update was persisted.
	updated, getErr2 := runStore.GetRun("run-retry-gen", false)
	require.Nil(t, getErr2)
	assert.Equal(t, model.RuntimeStateRunning, updated.State)
	assert.Equal(t, "wf2", string(updated.WorkflowRuntimeManifest))
}

// Regression: terminal-state matching must use raw legacy strings. ToString()
// normalizes to v2 ("Failed" -> "FAILED"), which made the Conditions fallback
// dead code and broke retry for legacy v1 rows with State NULL.
func TestClaimRunForRetry_LegacyConditionsRow(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	expStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	require.NoError(t, err)
	expStore.CreateExperiment(&model.Experiment{Name: "exp1"})
	runStore := NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect)

	_, err = runStore.CreateRun(&model.Run{
		UUID:         "run-legacy-conditions",
		ExperimentId: defaultFakeExpId,
		K8SName:      "run-legacy-conditions",
		DisplayName:  "run-legacy-conditions",
		Namespace:    "ns1",
		StorageState: model.StorageStateAvailable,
		RunDetails: model.RunDetails{
			CreatedAtInSec:          1,
			FinishedAtInSec:         100,
			State:                   model.RuntimeStateFailed,
			Conditions:              string(model.RuntimeStateFailedV1),
			WorkflowRuntimeManifest: "wf1",
		},
	})
	require.Nil(t, err)

	// Simulate a legacy v1 row: State NULL, terminal status only in Conditions.
	_, err = db.Exec(`UPDATE run_details SET State = NULL WHERE UUID = ?`, "run-legacy-conditions")
	require.Nil(t, err)

	originalState, originalConditions, originalFinishedAt, claimGeneration, claimErr := runStore.ClaimRunForRetry("run-legacy-conditions", false)
	require.Nil(t, claimErr, "legacy v1 terminal rows must be claimable for retry")
	assert.Equal(t, "", originalState)
	assert.Equal(t, string(model.RuntimeStateFailedV1), originalConditions)
	assert.Equal(t, int64(100), originalFinishedAt)
	assert.Equal(t, int64(1), claimGeneration)
}

// Regression: RollbackRetryClaim must clear RetryClaimedAtInSec. Leaving it
// set made the reporter's orphaned-claim handling treat the restored terminal
// row as a live claim.
func TestRollbackRetryClaim_ClearsClaimTimestamp(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	expStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	require.NoError(t, err)
	expStore.CreateExperiment(&model.Experiment{Name: "exp1"})
	runStore := NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect)

	_, err = runStore.CreateRun(&model.Run{
		UUID:         "run-rollback-claim",
		ExperimentId: defaultFakeExpId,
		K8SName:      "run-rollback-claim",
		DisplayName:  "run-rollback-claim",
		Namespace:    "ns1",
		StorageState: model.StorageStateAvailable,
		RunDetails: model.RunDetails{
			CreatedAtInSec:          1,
			FinishedAtInSec:         100,
			State:                   model.RuntimeStateFailed,
			Conditions:              string(model.RuntimeStateFailedV1),
			WorkflowRuntimeManifest: "wf1",
		},
	})
	require.Nil(t, err)

	originalState, originalConditions, originalFinishedAt, claimGeneration, claimErr := runStore.ClaimRunForRetry("run-rollback-claim", false)
	require.Nil(t, claimErr)

	claimed, err := runStore.GetRun("run-rollback-claim", false)
	require.Nil(t, err)
	require.True(t, claimed.RetryClaimedAtInSec > 0)

	require.Nil(t, runStore.RollbackRetryClaim("run-rollback-claim", originalState, originalConditions, originalFinishedAt, claimGeneration))

	restored, err := runStore.GetRun("run-rollback-claim", false)
	require.Nil(t, err)
	assert.Equal(t, model.RuntimeStateFailed, restored.State)
	assert.Equal(t, int64(100), restored.FinishedAtInSec)
	assert.Equal(t, int64(0), restored.RetryClaimedAtInSec, "rollback must clear the claim timestamp")
	assert.Equal(t, claimGeneration, restored.RetryGeneration, "generation must stay monotonic across rollback")
}

// Regression: ArchiveExpiredRuns can commit ARCHIVED between RetryRun's
// pre-check and this claim taking its row lock. The locked read must catch it,
// otherwise the claim leaves the row PENDING and ARCHIVED at the same time.
func TestClaimRunForRetry_RejectsArchivedRun(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	expStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	require.Nil(t, err)
	expStore.CreateExperiment(&model.Experiment{Name: "exp1"})
	runStore := NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect)

	_, err = runStore.CreateRun(&model.Run{
		UUID:         "run-archived-claim",
		ExperimentId: defaultFakeExpId,
		K8SName:      "run-archived-claim",
		DisplayName:  "run-archived-claim",
		Namespace:    "ns1",
		StorageState: model.StorageStateAvailable,
		RunDetails: model.RunDetails{
			CreatedAtInSec:          1,
			FinishedAtInSec:         100,
			State:                   model.RuntimeStateFailed,
			Conditions:              string(model.RuntimeStateFailedV1),
			WorkflowRuntimeManifest: "wf1",
		},
	})
	require.Nil(t, err)
	require.Nil(t, runStore.ArchiveRun("run-archived-claim"))

	_, _, _, _, claimErr := runStore.ClaimRunForRetry("run-archived-claim", false)
	require.NotNil(t, claimErr)
	userError := claimErr.(*util.UserError)
	assert.Equal(t, codes.FailedPrecondition, userError.ExternalStatusCode())
	assert.Equal(t,
		"Failed to retry run run-archived-claim as it is archived. Unarchive the run first to allow it to be retried",
		userError.ExternalMessage())

	unchanged, err := runStore.GetRun("run-archived-claim", false)
	require.Nil(t, err)
	assert.Equal(t, model.RuntimeStateFailed, unchanged.State)
	assert.Equal(t, int64(100), unchanged.FinishedAtInSec)
	assert.Equal(t, int64(0), unchanged.RetryGeneration)
	assert.Equal(t, int64(0), unchanged.RetryClaimedAtInSec)
}

func TestClaimRunForRetry_RunNotFound(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	runStore := NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect)

	_, _, _, _, err := runStore.ClaimRunForRetry("no-such-run", false)
	require.NotNil(t, err)
	assert.Contains(t, err.Error(), "not found")
}

// The delete pass measures the observation window from ArchivedAtInSec: a run
// archived recently must survive even when it finished long before the cutoff.
// Rows archived before the column existed (ArchivedAtInSec=0) fall back to the
// FinishedAtInSec bound.
func TestDeleteExpiredArchivedRuns_HonorsArchivalWindow(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	expStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	require.NoError(t, err)
	expStore.CreateExperiment(&model.Experiment{Name: "exp1"})
	runStore := NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect)

	_, err = runStore.CreateRun(&model.Run{
		UUID:         "run-recently-archived",
		ExperimentId: defaultFakeExpId,
		K8SName:      "run-recently-archived",
		DisplayName:  "run-recently-archived",
		Namespace:    "ns1",
		StorageState: model.StorageStateArchived,
		RunDetails: model.RunDetails{
			CreatedAtInSec:  1,
			FinishedAtInSec: 100,
			State:           model.RuntimeStateSucceeded,
			Conditions:      string(model.RuntimeStateSucceededV1),
		},
	})
	require.Nil(t, err)

	// Archived after the cutoff: must not be deleted despite the old finish time.
	_, err = db.Exec(`UPDATE run_details SET ArchivedAtInSec = ? WHERE UUID = ?`, 1000, "run-recently-archived")
	require.Nil(t, err)

	deleted, err := runStore.DeleteExpiredArchivedRuns(200, 100)
	assert.Nil(t, err)
	assert.Equal(t, int64(0), deleted, "run archived after the cutoff must be kept for its observation window")

	// Archived before the cutoff: now eligible.
	_, err = db.Exec(`UPDATE run_details SET ArchivedAtInSec = ? WHERE UUID = ?`, 150, "run-recently-archived")
	require.Nil(t, err)

	deleted, err = runStore.DeleteExpiredArchivedRuns(200, 100)
	assert.Nil(t, err)
	assert.Equal(t, int64(1), deleted)
}

// The archive pass must stamp ArchivedAtInSec so the delete pass can measure
// the observation window from archival time.
func TestArchiveExpiredRuns_SetsArchivedAt(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	expStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	require.NoError(t, err)
	expStore.CreateExperiment(&model.Experiment{Name: "exp1"})
	runStore := NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect)

	_, err = runStore.CreateRun(&model.Run{
		UUID:         "run-archive-stamp",
		ExperimentId: defaultFakeExpId,
		K8SName:      "run-archive-stamp",
		DisplayName:  "run-archive-stamp",
		Namespace:    "ns1",
		StorageState: model.StorageStateAvailable,
		RunDetails: model.RunDetails{
			CreatedAtInSec:  1,
			FinishedAtInSec: 100,
			State:           model.RuntimeStateSucceeded,
			Conditions:      string(model.RuntimeStateSucceededV1),
		},
	})
	require.Nil(t, err)

	archived, err := runStore.ArchiveExpiredRuns(200, 100)
	assert.Nil(t, err)
	require.Equal(t, int64(1), archived)

	run, err := runStore.GetRun("run-archive-stamp", false)
	require.Nil(t, err)
	assert.Equal(t, model.StorageStateArchived, run.StorageState)
	assert.True(t, run.ArchivedAtInSec > 0, "archive pass must stamp ArchivedAtInSec")
}

// Regression: a retry that crashes after committing its claim but before
// creating the workflow leaves the row PENDING with no workflow to report it.
// A later claim must be able to take over once the claim has aged out (or its
// timestamp was cleared); a fresh claim must still be protected.
func TestClaimRunForRetry_TakesOverAbandonedClaim(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	expStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	require.NoError(t, err)
	expStore.CreateExperiment(&model.Experiment{Name: "exp1"})
	runStore := NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect)

	_, err = runStore.CreateRun(&model.Run{
		UUID:         "run-abandoned-claim",
		ExperimentId: defaultFakeExpId,
		K8SName:      "run-abandoned-claim",
		DisplayName:  "run-abandoned-claim",
		Namespace:    "ns1",
		StorageState: model.StorageStateAvailable,
		RunDetails: model.RunDetails{
			CreatedAtInSec:          1,
			FinishedAtInSec:         100,
			State:                   model.RuntimeStateFailed,
			Conditions:              string(model.RuntimeStateFailedV1),
			WorkflowRuntimeManifest: "wf1",
		},
	})
	require.Nil(t, err)

	_, _, _, firstGeneration, claimErr := runStore.ClaimRunForRetry("run-abandoned-claim", false)
	require.Nil(t, claimErr)
	require.Equal(t, int64(1), firstGeneration)

	// A fresh claim is protected: the row is PENDING with a recent timestamp.
	// Even with takeover authorized, a fresh claim is protected.
	_, _, _, _, secondErr := runStore.ClaimRunForRetry("run-abandoned-claim", true)
	require.NotNil(t, secondErr, "a fresh claim must not be taken over")
	assert.Contains(t, secondErr.Error(), "not in a terminal state")

	// Simulate the crash aftermath: claim timestamp gone (or aged out).
	_, err = db.Exec(`UPDATE run_details SET RetryClaimedAtInSec = 0 WHERE UUID = ?`, "run-abandoned-claim")
	require.Nil(t, err)

	// Without caller authorization the expired claim still cannot be taken.
	_, _, _, _, unauthorizedErr := runStore.ClaimRunForRetry("run-abandoned-claim", false)
	require.NotNil(t, unauthorizedErr, "takeover must require explicit caller authorization")

	_, _, _, takeoverGeneration, takeoverErr := runStore.ClaimRunForRetry("run-abandoned-claim", true)
	require.Nil(t, takeoverErr, "an abandoned claim must be recoverable by a new retry")
	assert.Equal(t, int64(2), takeoverGeneration, "takeover must advance the generation")
}

// Regression: the delete pass selects candidates with two index-aligned
// queries (archival-time-driven and legacy finish-time-driven) and must pick
// up both kinds in one call while respecting the batch cap.
func TestDeleteExpiredArchivedRuns_LegacyAndCurrentCandidates(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	expStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	require.NoError(t, err)
	expStore.CreateExperiment(&model.Experiment{Name: "exp1"})
	runStore := NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect)

	for _, id := range []string{"run-legacy-archived", "run-current-archived", "run-fresh-archived"} {
		_, err := runStore.CreateRun(&model.Run{
			UUID:         id,
			ExperimentId: defaultFakeExpId,
			K8SName:      id,
			DisplayName:  id,
			Namespace:    "ns1",
			StorageState: model.StorageStateArchived,
			RunDetails: model.RunDetails{
				CreatedAtInSec:  1,
				FinishedAtInSec: 100,
				State:           model.RuntimeStateSucceeded,
				Conditions:      string(model.RuntimeStateSucceededV1),
			},
		})
		require.Nil(t, err)
	}
	// Legacy: ArchivedAtInSec stays 0. Current: archived before the cutoff.
	// Fresh: archived after the cutoff, must survive.
	_, err = db.Exec(`UPDATE run_details SET ArchivedAtInSec = 150 WHERE UUID = ?`, "run-current-archived")
	require.Nil(t, err)
	_, err = db.Exec(`UPDATE run_details SET ArchivedAtInSec = 1000 WHERE UUID = ?`, "run-fresh-archived")
	require.Nil(t, err)

	deleted, err := runStore.DeleteExpiredArchivedRuns(200, 100)
	assert.Nil(t, err)
	assert.Equal(t, int64(2), deleted, "one legacy and one current candidate must both be deleted")

	_, err = runStore.GetRun("run-fresh-archived", false)
	assert.Nil(t, err, "recently archived run must survive its observation window")
}

func TestListRuns_FilterByPipelineId(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()

	expStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	require.NoError(t, err)
	_, err = expStore.CreateExperiment(&model.Experiment{Name: "exp_pipeline_filter"})
	require.NoError(t, err)
	runStore := NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect)

	targetPipelineID := "pipeline-aaa-bbb-ccc"
	otherPipelineID := "pipeline-xxx-yyy-zzz"

	run1 := &model.Run{
		UUID:         "pf-run-1",
		ExperimentId: defaultFakeExpId,
		K8SName:      "pf-run-1",
		DisplayName:  "run with target pipeline",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
		RunDetails: model.RunDetails{
			CreatedAtInSec:          1,
			Conditions:              "Running",
			State:                   model.RuntimeStateRunning,
			WorkflowRuntimeManifest: "workflow1",
		},
		PipelineSpec: model.PipelineSpec{
			PipelineId: targetPipelineID,
		},
	}
	run2 := &model.Run{
		UUID:         "pf-run-2",
		ExperimentId: defaultFakeExpId,
		K8SName:      "pf-run-2",
		DisplayName:  "run with other pipeline",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
		RunDetails: model.RunDetails{
			CreatedAtInSec:          2,
			Conditions:              "Succeeded",
			State:                   model.RuntimeStateSucceeded,
			WorkflowRuntimeManifest: "workflow2",
		},
		PipelineSpec: model.PipelineSpec{
			PipelineId: otherPipelineID,
		},
	}
	run3 := &model.Run{
		UUID:         "pf-run-3",
		ExperimentId: defaultFakeExpId,
		K8SName:      "pf-run-3",
		DisplayName:  "another run with target pipeline",
		StorageState: model.StorageStateAvailable,
		Namespace:    "ns1",
		RunDetails: model.RunDetails{
			CreatedAtInSec:          3,
			Conditions:              "Succeeded",
			State:                   model.RuntimeStateSucceeded,
			WorkflowRuntimeManifest: "workflow3",
		},
		PipelineSpec: model.PipelineSpec{
			PipelineId: targetPipelineID,
		},
	}

	_, err = runStore.CreateRun(run1)
	require.NoError(t, err)
	_, err = runStore.CreateRun(run2)
	require.NoError(t, err)
	_, err = runStore.CreateRun(run3)
	require.NoError(t, err)

	// Filter by pipeline_id using the filter predicate mechanism
	filterProto := &api.Filter{
		Predicates: []*api.Predicate{
			{
				Key:       "pipeline_id",
				Operation: api.Predicate_EQUALS,
				Value: &api.Predicate_StringValue{
					StringValue: targetPipelineID,
				},
			},
		},
	}
	newFilter, err := filter.New(filterProto)
	require.NoError(t, err)
	opts, err := list.NewOptions(&model.Run{}, 10, "", newFilter)
	require.NoError(t, err)

	runs, totalSize, _, err := runStore.ListRuns(&model.FilterContext{}, opts, false)
	assert.Nil(t, err)
	assert.Equal(t, 2, len(runs))
	assert.Equal(t, 2, totalSize)
	// Verify the returned runs are the ones with the target pipeline ID
	for _, r := range runs {
		assert.Equal(t, targetPipelineID, r.PipelineId)
	}
}

// TestListRuns_SortByPipelineIdPaginates covers the sort key that the pipeline_id
// mapping newly enables. It fails if the key is rejected, if the sort silently
// falls back to the default field, or if a row is skipped or repeated across a
// page boundary.
func TestListRuns_SortByPipelineIdPaginates(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()

	expStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	require.NoError(t, err)
	_, err = expStore.CreateExperiment(&model.Experiment{Name: "exp_pipeline_sort"})
	require.NoError(t, err)
	runStore := NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect)

	// Created in an order that does not match the pipeline ID ordering, so a
	// sort that silently fell back to the default field would be visible.
	for i, tc := range []struct{ runID, pipelineID string }{
		{"ps-run-b", "pipeline-b"},
		{"ps-run-c", "pipeline-c"},
		{"ps-run-a", "pipeline-a"},
	} {
		_, err := runStore.CreateRun(&model.Run{
			UUID:         tc.runID,
			ExperimentId: defaultFakeExpId,
			K8SName:      tc.runID,
			DisplayName:  tc.runID,
			StorageState: model.StorageStateAvailable,
			Namespace:    "ns1",
			RunDetails: model.RunDetails{
				CreatedAtInSec: int64(i + 1),
				Conditions:     "Succeeded",
				State:          model.RuntimeStateSucceeded,
			},
			PipelineSpec: model.PipelineSpec{PipelineId: tc.pipelineID},
		})
		require.NoError(t, err)
	}

	opts, err := list.NewOptions(&model.Run{}, 2, "pipeline_id", nil)
	require.NoError(t, err)

	firstPage, totalSize, nextPageToken, err := runStore.ListRuns(&model.FilterContext{}, opts, false)
	require.NoError(t, err)
	assert.Equal(t, 3, totalSize)
	require.Len(t, firstPage, 2)
	require.NotEmpty(t, nextPageToken, "a third run remains, so a page token must be issued")

	opts, err = list.NewOptionsFromToken(nextPageToken, 2)
	require.NoError(t, err)
	secondPage, _, _, err := runStore.ListRuns(&model.FilterContext{}, opts, false)
	require.NoError(t, err)
	require.Len(t, secondPage, 1)

	var got []string
	for _, r := range append(firstPage, secondPage...) {
		got = append(got, r.PipelineId)
	}
	assert.Equal(t, []string{"pipeline-a", "pipeline-b", "pipeline-c"}, got)
}

func TestListRuns_SortByExperimentIdAndRecurringRunIdPaginates(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()

	// Both sorted columns are filled out of lexicographic order, so a sort that
	// silently fell back to the default field would be visible.
	runs := []struct{ runID, experimentID, recurringRunID string }{
		{"sort-run-b", "123e4567-e89b-12d3-a456-4266554402bb", "recurring-b"},
		{"sort-run-c", "123e4567-e89b-12d3-a456-4266554403cc", "recurring-c"},
		{"sort-run-a", "123e4567-e89b-12d3-a456-4266554401aa", "recurring-a"},
	}

	jobStore := NewJobStore(db, util.NewFakeTimeForEpoch(), nil, testDialect)
	runStore := NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect)
	for i, tc := range runs {
		expStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(tc.experimentID, nil), testDialect)
		require.NoError(t, err)
		_, err = expStore.CreateExperiment(&model.Experiment{Name: "exp-" + tc.runID, Namespace: "ns1"})
		require.NoError(t, err)

		_, err = jobStore.CreateJob((&model.Job{
			UUID:           tc.recurringRunID,
			DisplayName:    tc.recurringRunID,
			K8SName:        tc.recurringRunID,
			Namespace:      "ns1",
			ExperimentId:   tc.experimentID,
			CreatedAtInSec: int64(i + 1),
			UpdatedAtInSec: int64(i + 1),
		}).ToV2())
		require.NoError(t, err)

		_, err = runStore.CreateRun(&model.Run{
			UUID:           tc.runID,
			ExperimentId:   tc.experimentID,
			RecurringRunId: tc.recurringRunID,
			K8SName:        tc.runID,
			DisplayName:    tc.runID,
			StorageState:   model.StorageStateAvailable,
			Namespace:      "ns1",
			RunDetails: model.RunDetails{
				CreatedAtInSec: int64(i + 1),
				Conditions:     "Succeeded",
				State:          model.RuntimeStateSucceeded,
			},
		})
		require.NoError(t, err)
	}

	// experiment_id and recurring_run_id map to the ExperimentUUID and JobUUID
	// columns, which are not the names of the Go fields holding them.
	for _, sortBy := range []string{"experiment_id", "recurring_run_id"} {
		t.Run(sortBy, func(t *testing.T) {
			opts, err := list.NewOptions(&model.Run{}, 2, sortBy, nil)
			require.NoError(t, err)

			firstPage, totalSize, nextPageToken, err := runStore.ListRuns(&model.FilterContext{}, opts, false)
			require.NoError(t, err)
			assert.Equal(t, 3, totalSize)
			require.Len(t, firstPage, 2)
			require.NotEmpty(t, nextPageToken, "a third run remains, so a page token must be issued")

			opts, err = list.NewOptionsFromToken(nextPageToken, 2)
			require.NoError(t, err)
			secondPage, _, _, err := runStore.ListRuns(&model.FilterContext{}, opts, false)
			require.NoError(t, err)
			require.Len(t, secondPage, 1)

			var got []string
			for _, run := range append(firstPage, secondPage...) {
				got = append(got, run.UUID)
			}
			assert.Equal(t, []string{"sort-run-a", "sort-run-b", "sort-run-c"}, got)
		})
	}
}

func TestListRuns_RejectsRetiredMetricSort(t *testing.T) {
	_, err := list.NewOptions(&model.Run{}, 10, "metric:accuracy", nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "Invalid sorting field")
}

func TestRunStorePropagatesSQLiteQueryError(t *testing.T) {
	db, dbDialect, store := initializeRunStore()
	defer db.Close()
	columns := dialect.QuoteAll(dbDialect.QuoteIdentifier, runColumns)
	columns[0] = "abs(-9223372036854775808) AS UUID"
	_, err := db.Exec("ALTER TABLE run_details RENAME TO source_run_details")
	require.NoError(t, err)
	_, err = db.Exec("CREATE VIEW run_details AS SELECT " + strings.Join(columns, ", ") + " FROM source_run_details")
	require.NoError(t, err)
	t.Run("GetRun", func(t *testing.T) {
		run, err := store.GetRun("1", false)
		require.ErrorContains(t, err, "integer overflow")
		require.Nil(t, run)
		require.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode())
	})
	t.Run("ListRuns", func(t *testing.T) {
		opts, err := list.NewOptions(&model.Run{}, 10, "", nil)
		require.NoError(t, err)
		runs, total, token, err := store.ListRuns(&model.FilterContext{}, opts, false)
		require.ErrorContains(t, err, "integer overflow")
		require.Nil(t, runs)
		require.Zero(t, total)
		require.Empty(t, token)
		require.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode())
	})
}

// Keep first-row error coverage independent of SQLite's eager query execution.
func TestScanRowsToRuns_IterationError(t *testing.T) {
	db, _, store := initializeRunStore()
	defer db.Close()
	columns := append(append([]string{}, runColumns...), "NULL")
	valid := "SELECT " + strings.Join(columns, ", ") + " FROM run_details WHERE UUID = '1'"
	columns[0] = "abs(-9223372036854775808)"
	invalid := "SELECT " + strings.Join(columns, ", ") + " FROM run_details WHERE UUID = '1'"
	t.Run("before first row", func(t *testing.T) {
		streamErr := errors.New("simulated row iteration failure")
		rows := queryErrStreamRows(t, columns, nil, streamErr)
		runs, err := store.scanRowsToRuns(rows)
		require.ErrorIs(t, rows.Err(), streamErr)
		require.ErrorIs(t, err, streamErr)
		require.Nil(t, runs, "incomplete query results must not be returned as successful runs")
	})
	for _, tc := range []struct{ name, query string }{
		{"after valid row", valid + " UNION ALL " + invalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := db.Query(tc.query)
			require.NoError(t, err)
			defer rows.Close()
			runs, err := store.scanRowsToRuns(rows)
			require.Error(t, rows.Err(), "fixture must fail during row iteration")
			require.ErrorIs(t, err, rows.Err())
			require.Nil(t, runs, "incomplete query results must not be returned as successful runs")
		})
	}
	t.Run("successful empty result", func(t *testing.T) {
		rows, err := db.Query(valid + " AND 1 = 0")
		require.NoError(t, err)
		defer rows.Close()
		runs, err := store.scanRowsToRuns(rows)
		require.NoError(t, err)
		require.Empty(t, runs)
	})
}

func TestGetRunLogScope(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		db, d := NewFakeDBOrFatal()
		defer db.Close()
		checkRunLogScope(t, db, d)
	})
	for _, driver := range []string{"mysql", "pgx"} {
		t.Run(driver, func(t *testing.T) {
			dbs, d := recurringIntegrationDatabases(t, driver)
			checkRunLogScope(t, dbs[0], d)
		})
	}
}

func checkRunLogScope(t *testing.T, db *sql.DB, d dialect.DBDialect) {
	t.Helper()
	clock := util.NewFakeTimeForEpoch()
	experiments, err := NewExperimentStore(db, clock, util.NewUUIDGenerator(), d)
	require.NoError(t, err)
	exp, err := experiments.CreateExperiment(&model.Experiment{Name: "parent", Namespace: "experiment-ns"})
	require.NoError(t, err)
	store := NewRunStore(db, clock, d)
	refs := NewResourceReferenceStore(db, nil, d)
	for _, tc := range []struct {
		id, namespace, expected string
	}{
		{"column", "run-ns", "run-ns"},
		{"reference", "", "legacy-ns"},
		{"experiment", model.NoNamespace, "experiment-ns"},
	} {
		_, err := store.CreateRun(&model.Run{UUID: tc.id, DisplayName: tc.id, K8SName: "workflow-" + tc.id, Namespace: tc.namespace})
		require.NoError(t, err)
		tx, err := db.Begin()
		require.NoError(t, err)
		err = refs.CreateResourceReferences(tx, []*model.ResourceReference{
			{ResourceUUID: tc.id, ResourceType: model.RunResourceType, ReferenceType: model.ExperimentResourceType, ReferenceUUID: exp.UUID, Relationship: model.OwnerRelationship},
			{ResourceUUID: tc.id, ResourceType: model.RunResourceType, ReferenceType: model.NamespaceResourceType, ReferenceUUID: "legacy-ns", Relationship: model.OwnerRelationship},
		})
		if err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		require.NoError(t, tx.Commit())
		namespace, workflow, err := store.GetRunLogScope(t.Context(), tc.id)
		require.NoError(t, err)
		require.Equal(t, tc.expected, namespace)
		require.Equal(t, "workflow-"+tc.id, workflow)
	}
	_, _, err = store.GetRunLogScope(t.Context(), "missing")
	require.True(t, util.IsUserErrorCodeMatch(err, codes.NotFound))
}

// Deleting an experiment and submitting a run lock the same row, so a run is
// never left without its experiment.
func TestCreateRuntimeRun_IsSerializedWithTheDeletionOfItsExperiment(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	// SQLite has one writer at a time, and in-memory databases need one
	// connection.
	db.SetMaxOpenConns(1)
	experiments, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	require.NoError(t, err)
	_, err = experiments.CreateExperiment(&model.Experiment{Name: "exp1"})
	require.NoError(t, err)
	runs := NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect)
	pending := func(uuid string) *model.Run {
		return &model.Run{
			UUID: uuid, ExperimentId: defaultFakeExpId, K8SName: uuid, DisplayName: uuid, Namespace: "ns1",
			StorageState: model.StorageStateAvailable,
			RunDetails:   model.RunDetails{CreatedAtInSec: 1, State: model.RuntimeStatePending},
		}
	}
	unlessUnfinished := func(tx *sql.Tx) error {
		unfinished, err := runs.UnfinishedRuntimeRunsOfExperiment(tx, defaultFakeExpId)
		if err != nil {
			return err
		}
		if len(unfinished) > 0 {
			return fmt.Errorf("unfinished runs: %v", unfinished)
		}
		return nil
	}

	// The deletion has found no unfinished run but has not committed.
	paused, resume := make(chan struct{}), make(chan struct{})
	// Also on failure: an open transaction keeps the only connection.
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	deleted := make(chan error, 1)
	go func() {
		deleted <- experiments.DeleteExperimentUnless(defaultFakeExpId, func(tx *sql.Tx) error {
			if err := unlessUnfinished(tx); err != nil {
				return err
			}
			close(paused)
			<-resume
			return nil
		})
	}()
	<-paused
	submitted := make(chan error, 1)
	go func() {
		_, err := runs.CreateRuntimeRun(pending("submitted-meanwhile"), "")
		submitted <- err
	}()
	select {
	case err := <-submitted:
		t.Fatalf("a run was submitted while its experiment was being deleted: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	release()
	require.NoError(t, <-deleted)

	err = <-submitted
	require.Error(t, err, "a run was accepted for an experiment that was deleted while it was submitted")
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.NotFound), err)
	assert.Contains(t, err.Error(), defaultFakeExpId)
	for _, table := range []string{"run_details", "runtime_runs"} {
		var left int
		require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM "+table).Scan(&left))
		assert.Zero(t, left, "a refused submission left a row in %s", table)
	}
}

// The other order: the deletion sees the submitted run and deletes nothing.
func TestDeleteExperimentUnless_SeesTheUnfinishedRuntimeRunsOfThatExperiment(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	experiments, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	require.NoError(t, err)
	_, err = experiments.CreateExperiment(&model.Experiment{Name: "exp1"})
	require.NoError(t, err)
	_, err = db.Exec("INSERT INTO experiments (UUID, Name, Namespace, StorageState, Description, CreatedAtInSec, LastRunCreatedAtInSec) VALUES ('other-experiment', 'exp2', '', 'AVAILABLE', '', 1, 0)")
	require.NoError(t, err)
	runs := NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect)
	run := func(uuid, experiment string, state model.RuntimeState) *model.Run {
		return &model.Run{
			UUID: uuid, ExperimentId: experiment, K8SName: uuid, DisplayName: uuid, Namespace: "ns1",
			StorageState: model.StorageStateAvailable,
			RunDetails:   model.RunDetails{CreatedAtInSec: 1, State: state},
		}
	}
	for _, created := range []*model.Run{
		run("pending", defaultFakeExpId, model.RuntimeStatePending),
		run("running", defaultFakeExpId, model.RuntimeStateRunning),
		run("stopping", defaultFakeExpId, model.RuntimeStateCancelling),
		run("done", defaultFakeExpId, model.RuntimeStateSucceeded),
		run("elsewhere", "other-experiment", model.RuntimeStateRunning),
	} {
		_, err = runs.CreateRuntimeRun(created, "")
		require.NoError(t, err)
	}
	// A run that Argo Workflows executes is not the runtime's to wait for.
	_, err = runs.CreateRun(run("argo-run", defaultFakeExpId, model.RuntimeStateRunning))
	require.NoError(t, err)

	var seen []string
	err = experiments.DeleteExperimentUnless(defaultFakeExpId, func(tx *sql.Tx) error {
		var err error
		if seen, err = runs.UnfinishedRuntimeRunsOfExperiment(tx, defaultFakeExpId); err != nil {
			return err
		}
		return errors.New("refused")
	})
	require.EqualError(t, err, "refused", "the reason for a refusal is returned as it is")
	assert.ElementsMatch(t, []string{"pending", "running", "stopping"}, seen)
	_, err = experiments.GetExperiment(defaultFakeExpId)
	require.NoError(t, err, "a refused deletion deletes nothing")

	require.NoError(t, experiments.DeleteExperimentUnless("other-experiment", func(*sql.Tx) error { return nil }))
	_, err = experiments.GetExperiment("other-experiment")
	require.Error(t, err)
}

func TestListRuns_WithTagFilter(t *testing.T) {
	db, _, runStore := initializeRunStore()
	defer db.Close()

	newRun := func(uuid, env string) *model.Run {
		return &model.Run{
			UUID:         uuid,
			ExperimentId: defaultFakeExpId,
			K8SName:      "run" + uuid,
			DisplayName:  "run" + uuid,
			StorageState: model.StorageStateAvailable,
			Namespace:    "n1",
			Tags:         map[string]string{"env": env},
			RunDetails: model.RunDetails{
				CreatedAtInSec:          4,
				ScheduledAtInSec:        4,
				Conditions:              "Succeeded",
				State:                   model.RuntimeStateSucceeded,
				WorkflowRuntimeManifest: model.LargeText("workflow" + uuid),
			},
		}
	}
	_, err := runStore.CreateRun(newRun("4", "prod"))
	assert.Nil(t, err)
	_, err = runStore.CreateRun(newRun("5", "dev"))
	assert.Nil(t, err)

	gotRun, err := runStore.GetRun("4", false)
	assert.Nil(t, err)
	assert.Equal(t, map[string]string{"env": "prod"}, gotRun.Tags)

	opts, _ := list.NewOptions(&model.Run{}, 10, "", nil)
	runs, totalSize, _, err := runStore.ListRuns(&model.FilterContext{}, opts, false, map[string]string{"env": "prod"})
	assert.Nil(t, err)
	assert.Equal(t, 1, totalSize)
	require.Len(t, runs, 1)
	assert.Equal(t, "4", runs[0].UUID)
	assert.Equal(t, map[string]string{"env": "prod"}, runs[0].Tags)

	runs, totalSize, _, err = runStore.ListRuns(&model.FilterContext{}, opts, false, map[string]string{"env": "staging"})
	assert.Nil(t, err)
	assert.Equal(t, 0, totalSize)
	assert.Equal(t, 0, len(runs))
}
