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
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	api "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/apiserver/filter"
	"github.com/kubeflow/pipelines/backend/src/apiserver/list"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	swfapi "github.com/kubeflow/pipelines/backend/src/crd/pkg/apis/scheduledworkflow/v1beta1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	defaultFakeExpId    = "123e4567-e89b-12d3-a456-426655440000"
	defaultFakeExpIdTwo = "123e4567-e89b-12d3-a456-426655440001"
)

func initializeDBAndStore() (*sql.DB, dialect.DBDialect, *JobStore) {
	db, testDialect := NewFakeDBOrFatal()
	expStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	if err != nil {
		panic(err)
	}
	expStore.CreateExperiment(&model.Experiment{Name: "exp1", Namespace: "n1"})
	expStore, err = NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpIdTwo, nil), testDialect)
	if err != nil {
		panic(err)
	}
	expStore.CreateExperiment(&model.Experiment{Name: "exp2", Namespace: "n1"})
	expStore.CreateExperiment(&model.Experiment{Name: "exp2", Namespace: "n1"})
	pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpIdTwo, nil), testDialect)
	pipeline, _ := pipelineStore.CreatePipeline(&model.Pipeline{Name: "p1"})
	jobStore := NewJobStore(db, util.NewFakeTimeForEpoch(), nil, testDialect)
	job1 := &model.Job{
		UUID:        "1",
		DisplayName: "pp 1",
		K8SName:     "pp1",
		Namespace:   "n1",
		Enabled:     true,
		Conditions:  "ready",
		Trigger: model.Trigger{
			PeriodicSchedule: model.PeriodicSchedule{
				PeriodicScheduleStartTimeInSec: util.Int64Pointer(1),
				PeriodicScheduleEndTimeInSec:   util.Int64Pointer(2),
				IntervalSecond:                 util.Int64Pointer(3),
			},
		},
		PipelineSpec: model.PipelineSpec{
			PipelineId:   pipeline.UUID,
			PipelineName: "p1",
		},
		CreatedAtInSec: 1,
		UpdatedAtInSec: 1,
		ExperimentId:   defaultFakeExpId,
	}
	jobStore.CreateJob(job1.ToV2())
	job2 := &model.Job{
		UUID:        "2",
		DisplayName: "pp 2",
		K8SName:     "pp2",
		Namespace:   "n1",
		PipelineSpec: model.PipelineSpec{
			PipelineId:   pipeline.UUID,
			PipelineName: "p1",
		},
		Conditions: "ready",
		Trigger: model.Trigger{
			CronSchedule: model.CronSchedule{
				CronScheduleStartTimeInSec: util.Int64Pointer(1),
				CronScheduleEndTimeInSec:   util.Int64Pointer(2),
				Cron:                       util.StringPointer("1 * *"),
			},
		},
		NoCatchup:      true,
		Enabled:        true,
		CreatedAtInSec: 2,
		UpdatedAtInSec: 2,
		ExperimentId:   defaultFakeExpIdTwo,
	}
	jobStore.CreateJob(job2.ToV2())

	return db, testDialect, jobStore
}

func TestListJobs_Pagination(t *testing.T) {
	db, _, jobStore := initializeDBAndStore()
	defer db.Close()

	jobsExpected := []*model.Job{
		{
			UUID:        "1",
			DisplayName: "pp 1",
			K8SName:     "pp1",
			Namespace:   "n1",
			PipelineSpec: model.PipelineSpec{
				PipelineId:   DefaultFakePipelineIdTwo,
				PipelineName: "p1",
			},
			Conditions: "ready",
			Enabled:    true,
			Trigger: model.Trigger{
				PeriodicSchedule: model.PeriodicSchedule{
					PeriodicScheduleStartTimeInSec: util.Int64Pointer(1),
					PeriodicScheduleEndTimeInSec:   util.Int64Pointer(2),
					IntervalSecond:                 util.Int64Pointer(3),
				},
			},
			CreatedAtInSec: 1,
			UpdatedAtInSec: 1,
			ExperimentId:   defaultFakeExpId,
		},
	}
	jobsExpected[0] = jobsExpected[0].ToV2()
	opts, err := list.NewOptions(&model.Job{}, 1, "name", nil)
	assert.Nil(t, err)
	jobs, total_size, nextPageToken, err := jobStore.ListJobs(&model.FilterContext{}, opts)
	jobs[0] = jobs[0].ToV2()

	assert.Nil(t, err)
	assert.NotEmpty(t, nextPageToken)
	assert.Equal(t, 2, total_size)
	assert.Equal(t, jobsExpected, jobs)

	jobsExpected2 := []*model.Job{
		{
			UUID:        "2",
			DisplayName: "pp 2",
			K8SName:     "pp2",
			Namespace:   "n1",
			PipelineSpec: model.PipelineSpec{
				PipelineId:   DefaultFakePipelineIdTwo,
				PipelineName: "p1",
			},
			Enabled: true,
			Trigger: model.Trigger{
				CronSchedule: model.CronSchedule{
					CronScheduleStartTimeInSec: util.Int64Pointer(1),
					CronScheduleEndTimeInSec:   util.Int64Pointer(2),
					Cron:                       util.StringPointer("1 * *"),
				},
			},
			NoCatchup:      true,
			CreatedAtInSec: 2,
			UpdatedAtInSec: 2,
			Conditions:     "ready",
			ExperimentId:   defaultFakeExpIdTwo,
		},
	}
	jobsExpected2[0] = jobsExpected2[0].ToV2()

	opts, err = list.NewOptionsFromToken(nextPageToken, 1)
	assert.Nil(t, err)
	jobs, total_size, newToken, err := jobStore.ListJobs(&model.FilterContext{}, opts)
	jobs[0] = jobs[0].ToV2()
	assert.Nil(t, err)
	assert.Equal(t, "", newToken)
	assert.Equal(t, 2, total_size)
	assert.Equal(t, jobsExpected2, jobs)
}

func TestListJobs_TotalSizeWithNoFilter(t *testing.T) {
	db, _, jobStore := initializeDBAndStore()
	defer db.Close()

	opts, _ := list.NewOptions(&model.Job{}, 4, "name", nil)

	// No filter
	jobs, total_size, _, err := jobStore.ListJobs(&model.FilterContext{}, opts)
	assert.Nil(t, err)
	assert.Equal(t, 2, len(jobs))
	assert.Equal(t, 2, total_size)
}

func TestListJobs_TotalSizeWithFilter(t *testing.T) {
	db, _, jobStore := initializeDBAndStore()
	defer db.Close()

	// Add a filter
	protoFilter := &api.Filter{
		Predicates: []*api.Predicate{
			{
				Key:       "name",
				Operation: api.Predicate_IN,
				Value: &api.Predicate_StringValues_{
					StringValues: &api.Predicate_StringValues{
						Values: []string{"pp 1"},
					},
				},
			},
		},
	}
	newFilter, _ := filter.New(protoFilter)
	opts, _ := list.NewOptions(&model.Job{}, 4, "name", newFilter)
	jobs, total_size, _, err := jobStore.ListJobs(&model.FilterContext{}, opts)
	assert.Nil(t, err)
	assert.Equal(t, 1, len(jobs))
	assert.Equal(t, 1, total_size)
}

func TestListJobs_Pagination_Descent(t *testing.T) {
	db, _, jobStore := initializeDBAndStore()
	defer db.Close()

	jobsExpected := []*model.Job{
		{
			UUID:        "2",
			DisplayName: "pp 2",
			K8SName:     "pp2",
			Namespace:   "n1",
			PipelineSpec: model.PipelineSpec{
				PipelineId:   DefaultFakePipelineIdTwo,
				PipelineName: "p1",
			},
			Enabled:    true,
			Conditions: "ready",
			Trigger: model.Trigger{
				CronSchedule: model.CronSchedule{
					CronScheduleStartTimeInSec: util.Int64Pointer(1),
					CronScheduleEndTimeInSec:   util.Int64Pointer(2),
					Cron:                       util.StringPointer("1 * *"),
				},
			},
			NoCatchup:      true,
			CreatedAtInSec: 2,
			UpdatedAtInSec: 2,
			ExperimentId:   defaultFakeExpIdTwo,
		},
	}
	jobsExpected[0] = jobsExpected[0].ToV2()
	opts, err := list.NewOptions(&model.Job{}, 1, "name desc", nil)
	assert.Nil(t, err)
	jobs, total_size, nextPageToken, err := jobStore.ListJobs(&model.FilterContext{}, opts)
	jobs[0] = jobs[0].ToV2()
	assert.Nil(t, err)
	assert.NotEmpty(t, nextPageToken)
	assert.Equal(t, 2, total_size)
	assert.Equal(t, jobsExpected, jobs)

	jobsExpected2 := []*model.Job{
		{
			UUID:        "1",
			DisplayName: "pp 1",
			K8SName:     "pp1",
			Namespace:   "n1",
			PipelineSpec: model.PipelineSpec{
				PipelineId:   DefaultFakePipelineIdTwo,
				PipelineName: "p1",
			},
			Enabled:    true,
			Conditions: "ready",
			Trigger: model.Trigger{
				PeriodicSchedule: model.PeriodicSchedule{
					PeriodicScheduleStartTimeInSec: util.Int64Pointer(1),
					PeriodicScheduleEndTimeInSec:   util.Int64Pointer(2),
					IntervalSecond:                 util.Int64Pointer(3),
				},
			},
			NoCatchup:      false,
			CreatedAtInSec: 1,
			UpdatedAtInSec: 1,
			ExperimentId:   defaultFakeExpId,
		},
	}
	jobsExpected2[0] = jobsExpected2[0].ToV2()
	opts, err = list.NewOptionsFromToken(nextPageToken, 2)
	assert.Nil(t, err)
	jobs, total_size, newToken, err := jobStore.ListJobs(&model.FilterContext{}, opts)
	jobs[0] = jobs[0].ToV2()
	assert.Nil(t, err)
	assert.Equal(t, "", newToken)
	assert.Equal(t, 2, total_size)
	assert.Equal(t, jobsExpected2, jobs)
}

func TestListJobs_Pagination_LessThanPageSize(t *testing.T) {
	db, _, jobStore := initializeDBAndStore()
	defer db.Close()

	jobsExpected := []*model.Job{
		{
			UUID:        "1",
			DisplayName: "pp 1",
			K8SName:     "pp1",
			Namespace:   "n1",
			PipelineSpec: model.PipelineSpec{
				PipelineId:   DefaultFakePipelineIdTwo,
				PipelineName: "p1",
			},
			Enabled:    true,
			Conditions: "ready",
			Trigger: model.Trigger{
				PeriodicSchedule: model.PeriodicSchedule{
					PeriodicScheduleStartTimeInSec: util.Int64Pointer(1),
					PeriodicScheduleEndTimeInSec:   util.Int64Pointer(2),
					IntervalSecond:                 util.Int64Pointer(3),
				},
			},
			CreatedAtInSec: 1,
			UpdatedAtInSec: 1,
			ExperimentId:   defaultFakeExpId,
		},
		{
			UUID:        "2",
			DisplayName: "pp 2",
			K8SName:     "pp2",
			Namespace:   "n1",
			PipelineSpec: model.PipelineSpec{
				PipelineId:   DefaultFakePipelineIdTwo,
				PipelineName: "p1",
			},
			Enabled:    true,
			Conditions: "ready",
			Trigger: model.Trigger{
				CronSchedule: model.CronSchedule{
					CronScheduleStartTimeInSec: util.Int64Pointer(1),
					CronScheduleEndTimeInSec:   util.Int64Pointer(2),
					Cron:                       util.StringPointer("1 * *"),
				},
			},
			NoCatchup:      true,
			CreatedAtInSec: 2,
			UpdatedAtInSec: 2,
			ExperimentId:   defaultFakeExpIdTwo,
		},
	}
	jobsExpected[0] = jobsExpected[0].ToV2()
	jobsExpected[1] = jobsExpected[1].ToV2()
	opts, err := list.NewOptions(&model.Job{}, 2, "name", nil)
	assert.Nil(t, err)
	jobs, total_size, nextPageToken, err := jobStore.ListJobs(&model.FilterContext{}, opts)
	jobs[0] = jobs[0].ToV2()
	jobs[1] = jobs[1].ToV2()
	assert.Nil(t, err)
	assert.Equal(t, "", nextPageToken)
	assert.Equal(t, 2, total_size)
	assert.Equal(t, jobsExpected, jobs)
}

func TestListJobs_FilterByReferenceKey(t *testing.T) {
	db, _, jobStore := initializeDBAndStore()
	defer db.Close()

	jobsExpected := []*model.Job{
		{
			UUID:        "1",
			DisplayName: "pp 1",
			K8SName:     "pp1",
			Namespace:   "n1",
			PipelineSpec: model.PipelineSpec{
				PipelineId:   DefaultFakePipelineIdTwo,
				PipelineName: "p1",
			},
			Enabled:    true,
			Conditions: "ready",
			Trigger: model.Trigger{
				PeriodicSchedule: model.PeriodicSchedule{
					PeriodicScheduleStartTimeInSec: util.Int64Pointer(1),
					PeriodicScheduleEndTimeInSec:   util.Int64Pointer(2),
					IntervalSecond:                 util.Int64Pointer(3),
				},
			},
			CreatedAtInSec: 1,
			UpdatedAtInSec: 1,
			ExperimentId:   defaultFakeExpId,
		},
	}
	jobsExpected[0] = jobsExpected[0].ToV2()
	opts, err := list.NewOptions(&model.Job{}, 2, "name", nil)
	assert.Nil(t, err)
	jobs, total_size, nextPageToken, err := jobStore.ListJobs(
		&model.FilterContext{ReferenceKey: &model.ReferenceKey{Type: model.ExperimentResourceType, ID: defaultFakeExpId}}, opts)
	jobs[0] = jobs[0].ToV2()
	assert.Nil(t, err)
	assert.Equal(t, "", nextPageToken)
	assert.Equal(t, 1, total_size)
	assert.Equal(t, jobsExpected, jobs)

	jobs, total_size, nextPageToken, err = jobStore.ListJobs(
		&model.FilterContext{ReferenceKey: &model.ReferenceKey{Type: model.NamespaceResourceType, ID: "n1"}}, opts)
	jobs[0] = jobs[0].ToV2()
	assert.Nil(t, err)
	assert.Equal(t, "", nextPageToken)
	assert.Equal(t, 2, total_size) // both test jobs belong to namespace `n1`
}

func TestListJobsError(t *testing.T) {
	db, _, jobStore := initializeDBAndStore()
	defer db.Close()

	db.Close()
	opts, err := list.NewOptions(&model.Job{}, 2, "", nil)
	assert.Nil(t, err)
	_, _, _, err = jobStore.ListJobs(
		&model.FilterContext{}, opts)
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode(),
		"Expected to list job to return error")
}

func TestGetJob(t *testing.T) {
	db, _, jobStore := initializeDBAndStore()
	defer db.Close()

	jobExpected := &model.Job{
		UUID:        "1",
		DisplayName: "pp 1",
		K8SName:     "pp1",
		Namespace:   "n1",
		PipelineSpec: model.PipelineSpec{
			PipelineId:   DefaultFakePipelineIdTwo,
			PipelineName: "p1",
		},
		Conditions: "ready",
		Trigger: model.Trigger{
			PeriodicSchedule: model.PeriodicSchedule{
				PeriodicScheduleStartTimeInSec: util.Int64Pointer(1),
				PeriodicScheduleEndTimeInSec:   util.Int64Pointer(2),
				IntervalSecond:                 util.Int64Pointer(3),
			},
		},
		Enabled:        true,
		CreatedAtInSec: 1,
		UpdatedAtInSec: 1,
		ExperimentId:   defaultFakeExpId,
	}
	jobExpected = jobExpected.ToV2()
	job, err := jobStore.GetJob("1")
	assert.Nil(t, err)
	assert.Equal(t, jobExpected, job.ToV2(), "Got unexpected job")
}

func TestGetJob_NotFoundError(t *testing.T) {
	db, _, jobStore := initializeDBAndStore()
	defer db.Close()

	_, err := jobStore.GetJob("notexist")
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode(),
		"Expected get job to return not found error")
}

func TestGetJob_InternalError(t *testing.T) {
	db, _, jobStore := initializeDBAndStore()
	defer db.Close()

	db.Close()
	_, err := jobStore.GetJob("1")
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode(),
		"Expected get job to return internal error")
}

func TestCreateJob(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	expStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	assert.Nil(t, err)
	experiment, _ := expStore.CreateExperiment(&model.Experiment{Name: "exp1"})
	pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	pipeline, _ := pipelineStore.CreatePipeline(&model.Pipeline{Name: "p1"})
	jobStore := NewJobStore(db, util.NewFakeTimeForEpoch(), nil, testDialect)
	job := &model.Job{
		UUID:        "1",
		DisplayName: "pp 1",
		K8SName:     "pp1",
		Namespace:   "n1",
		PipelineSpec: model.PipelineSpec{
			Parameters:   `[{"name":"string1","value":"one"},{"name":"number2","value":"2"}]`,
			PipelineId:   pipeline.UUID,
			PipelineName: "p1",
		},
		CreatedAtInSec: 1,
		UpdatedAtInSec: 1,
		Enabled:        true,
		ExperimentId:   experiment.UUID,
	}

	job, err = jobStore.CreateJob(job.ToV2())
	assert.Nil(t, err)
	jobExpected := &model.Job{
		UUID:        "1",
		DisplayName: "pp 1",
		K8SName:     "pp1",
		Namespace:   "n1",
		PipelineSpec: model.PipelineSpec{
			Parameters:   `[{"name":"string1","value":"one"},{"name":"number2","value":"2"}]`,
			PipelineId:   pipeline.UUID,
			PipelineName: "p1",
		},
		Enabled:        true,
		CreatedAtInSec: 1,
		UpdatedAtInSec: 1,
		ExperimentId:   experiment.UUID,
	}
	jobExpected = jobExpected.ToV2()
	assert.Equal(t, jobExpected, job.ToV2(), "Got unexpected jobs")

	newJob, err := jobStore.GetJob(job.UUID)
	assert.Nil(t, err)
	assert.Equal(t, jobExpected, newJob.ToV2(), "Got unexpected jobs")

	assert.Equal(t, defaultFakeExpId, job.ExperimentId)
}

func TestCreateJob_V2(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	expStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	assert.Nil(t, err)
	expStore.CreateExperiment(&model.Experiment{Name: "exp1"})
	pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	pipeline, _ := pipelineStore.CreatePipeline(&model.Pipeline{Name: "p1"})
	jobStore := NewJobStore(db, util.NewFakeTimeForEpoch(), nil, testDialect)
	job := &model.Job{
		UUID:        "1",
		DisplayName: "pp 1",
		K8SName:     "pp1",
		Namespace:   "n1",
		PipelineSpec: model.PipelineSpec{
			PipelineId:   pipeline.UUID,
			PipelineName: "p1",
			RuntimeConfig: model.RuntimeConfig{
				Parameters:   `[{"name":"param1","value":"world1"}]`,
				PipelineRoot: "gs://my-bucket/path/to/root/run1",
			},
		},
		CreatedAtInSec: 1,
		UpdatedAtInSec: 1,
		Enabled:        true,
		ExperimentId:   defaultFakeExpId,
	}

	job, err = jobStore.CreateJob(job.ToV2())
	assert.Nil(t, err)
	jobExpected := &model.Job{
		UUID:        "1",
		DisplayName: "pp 1",
		K8SName:     "pp1",
		Namespace:   "n1",
		PipelineSpec: model.PipelineSpec{
			PipelineId:   pipeline.UUID,
			PipelineName: "p1",
			RuntimeConfig: model.RuntimeConfig{
				Parameters:   `[{"name":"param1","value":"world1"}]`,
				PipelineRoot: "gs://my-bucket/path/to/root/run1",
			},
		},
		Enabled:        true,
		CreatedAtInSec: 1,
		UpdatedAtInSec: 1,
		ExperimentId:   defaultFakeExpId,
	}
	jobExpected = jobExpected.ToV2()
	assert.Equal(t, jobExpected, job.ToV2(), "Got unexpected jobs")

	assert.Equal(t, defaultFakeExpId, job.ExperimentId)
}

func TestCreateJobError(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	jobStore := NewJobStore(db, util.NewFakeTimeForEpoch(), nil, testDialect)
	db.Close()
	job := &model.Job{
		UUID:        "1",
		DisplayName: "pp 1",
		K8SName:     "pp1",
		Namespace:   "n1",
		PipelineSpec: model.PipelineSpec{
			PipelineId:   "1",
			PipelineName: "p1",
		},
		Enabled:      true,
		ExperimentId: defaultFakeExpId,
	}

	_, err := jobStore.CreateJob(job.ToV2())
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode(),
		"Expected create job to return error")
}

func TestEnableJob(t *testing.T) {
	db, _, jobStore := initializeDBAndStore()
	defer db.Close()

	err := jobStore.ChangeJobModeAtGeneration("1", false, 0)
	assert.Nil(t, err)

	jobExpected := &model.Job{
		UUID:        "1",
		DisplayName: "pp 1",
		K8SName:     "pp1",
		Namespace:   "n1",
		PipelineSpec: model.PipelineSpec{
			PipelineId:   DefaultFakePipelineIdTwo,
			PipelineName: "p1",
		},
		Conditions: "ENABLED",
		Enabled:    false,
		Trigger: model.Trigger{
			PeriodicSchedule: model.PeriodicSchedule{
				PeriodicScheduleStartTimeInSec: util.Int64Pointer(1),
				PeriodicScheduleEndTimeInSec:   util.Int64Pointer(2),
				IntervalSecond:                 util.Int64Pointer(3),
			},
		},
		CreatedAtInSec: 1,
		UpdatedAtInSec: 3,
		ExperimentId:   defaultFakeExpId,
	}

	job, err := jobStore.GetJob("1")
	assert.Nil(t, err)
	assert.Equal(t, jobExpected.ToV2(), job.ToV2(), "Got unexpected job")

	err = jobStore.ChangeJobModeAtGeneration("1", true, 0)
	assert.Nil(t, err)

	jobExpected2 := &model.Job{
		UUID:        "1",
		DisplayName: "pp 1",
		K8SName:     "pp1",
		Namespace:   "n1",
		PipelineSpec: model.PipelineSpec{
			PipelineId:   DefaultFakePipelineIdTwo,
			PipelineName: "p1",
		},
		Conditions: "ENABLED",
		Enabled:    true,
		Trigger: model.Trigger{
			PeriodicSchedule: model.PeriodicSchedule{
				PeriodicScheduleStartTimeInSec: util.Int64Pointer(1),
				PeriodicScheduleEndTimeInSec:   util.Int64Pointer(2),
				IntervalSecond:                 util.Int64Pointer(3),
			},
		},
		CreatedAtInSec: 1,
		UpdatedAtInSec: 4,
		ExperimentId:   defaultFakeExpId,
	}

	job, err = jobStore.GetJob("1")
	assert.Nil(t, err)
	assert.Equal(t, jobExpected2.ToV2(), job.ToV2(), "Got unexpected job")
}

func TestEnableJob_NoOpRecordsModeRequest(t *testing.T) {
	db, _, jobStore := initializeDBAndStore()
	defer db.Close()

	err := jobStore.ChangeJobModeAtGeneration("1", true, 0)
	assert.Nil(t, err)

	jobExpected := &model.Job{
		UUID:        "1",
		DisplayName: "pp 1",
		K8SName:     "pp1",
		Namespace:   "n1",
		PipelineSpec: model.PipelineSpec{
			PipelineId:   DefaultFakePipelineIdTwo,
			PipelineName: "p1",
		},
		Conditions: "ready",
		Enabled:    true,
		Trigger: model.Trigger{
			PeriodicSchedule: model.PeriodicSchedule{
				PeriodicScheduleStartTimeInSec: util.Int64Pointer(1),
				PeriodicScheduleEndTimeInSec:   util.Int64Pointer(2),
				IntervalSecond:                 util.Int64Pointer(3),
			},
		},
		CreatedAtInSec: 1,
		UpdatedAtInSec: 3,
		ExperimentId:   defaultFakeExpId,
	}

	job, err := jobStore.GetJob("1")
	assert.Nil(t, err)
	assert.Equal(t, jobExpected.ToV2(), job.ToV2(), "Got unexpected job")
}

func TestEnableJob_DatabaseError(t *testing.T) {
	db, _, jobStore := initializeDBAndStore()
	defer db.Close()

	db.Close()

	// Enabling the job.
	err := jobStore.ChangeJobModeAtGeneration("1", true, 0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "database is closed")
}

func TestUpdateJob_Success(t *testing.T) {
	db, _, jobStore := initializeDBAndStore()
	defer db.Close()

	jobExpected := &model.Job{
		UUID:        "1",
		DisplayName: "pp 1",
		K8SName:     "pp1",
		Namespace:   "n1",
		PipelineSpec: model.PipelineSpec{
			PipelineId:   DefaultFakePipelineIdTwo,
			PipelineName: "p1",
		},
		Conditions: "ready",
		Enabled:    true,
		Trigger: model.Trigger{
			PeriodicSchedule: model.PeriodicSchedule{
				PeriodicScheduleStartTimeInSec: util.Int64Pointer(1),
				PeriodicScheduleEndTimeInSec:   util.Int64Pointer(2),
				IntervalSecond:                 util.Int64Pointer(3),
			},
		},
		CreatedAtInSec: 1,
		UpdatedAtInSec: 1,
		ExperimentId:   defaultFakeExpId,
	}

	job, err := jobStore.GetJob("1")
	assert.Nil(t, err)
	assert.Equal(t, jobExpected.ToV2(), job.ToV2())

	swf := util.NewScheduledWorkflow(&swfapi.ScheduledWorkflow{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "kubeflow.org/v1beta1",
			Kind:       "ScheduledWorkflow",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "MY_NAME",
			Namespace: "n1",
			UID:       "1",
		},
		Spec: swfapi.ScheduledWorkflowSpec{
			Enabled:        false,
			MaxConcurrency: util.Int64Pointer(200),
			NoCatchup:      util.BoolPointer(true),
			Workflow: &swfapi.WorkflowResource{
				Parameters: []swfapi.Parameter{
					{Name: "PARAM1", Value: "NEW_VALUE1"},
				},
			},
			Trigger: swfapi.Trigger{
				CronSchedule: &swfapi.CronSchedule{
					StartTime: util.MetaV1TimePointer(metav1.NewTime(time.Unix(10, 0).UTC())),
					EndTime:   util.MetaV1TimePointer(metav1.NewTime(time.Unix(20, 0).UTC())),
					Cron:      "MY_CRON",
				},
				PeriodicSchedule: &swfapi.PeriodicSchedule{
					StartTime:      util.MetaV1TimePointer(metav1.NewTime(time.Unix(30, 0).UTC())),
					EndTime:        util.MetaV1TimePointer(metav1.NewTime(time.Unix(40, 0).UTC())),
					IntervalSecond: 50,
				},
			},
		},
		Status: swfapi.ScheduledWorkflowStatus{
			Conditions: []swfapi.ScheduledWorkflowCondition{
				{
					Type:    swfapi.ScheduledWorkflowEnabled,
					Status:  corev1.ConditionTrue,
					Reason:  string(swfapi.ScheduledWorkflowEnabled),
					Message: "The schedule is enabled",
				},
			},
		},
	})

	err = jobStore.UpdateJob(swf)
	assert.Nil(t, err)

	jobExpected = &model.Job{
		UUID:           "1",
		DisplayName:    "pp 1",
		K8SName:        "MY_NAME",
		Namespace:      "n1",
		Enabled:        false,
		Conditions:     "ENABLED",
		CreatedAtInSec: 1,
		UpdatedAtInSec: 3,
		MaxConcurrency: 200,
		NoCatchup:      true,
		PipelineSpec: model.PipelineSpec{
			PipelineId:   DefaultFakePipelineIdTwo,
			PipelineName: "p1",
			Parameters:   "[{\"name\":\"PARAM1\",\"value\":\"NEW_VALUE1\"}]",
		},
		Trigger: model.Trigger{
			CronSchedule: model.CronSchedule{
				CronScheduleStartTimeInSec: util.Int64Pointer(10),
				CronScheduleEndTimeInSec:   util.Int64Pointer(20),
				Cron:                       util.StringPointer("MY_CRON"),
			},
			PeriodicSchedule: model.PeriodicSchedule{
				PeriodicScheduleStartTimeInSec: util.Int64Pointer(30),
				PeriodicScheduleEndTimeInSec:   util.Int64Pointer(40),
				IntervalSecond:                 util.Int64Pointer(50),
			},
		},
		ExperimentId: defaultFakeExpId,
	}
	job, err = jobStore.GetJob("1")
	assert.Nil(t, err)
	assert.Equal(t, jobExpected.ToV2(), job.ToV2())
}

func TestUpdateJobStatus_PreservesAuthorizedSpecification(t *testing.T) {
	for _, version := range []string{"kubeflow.org/v1beta1", "kubeflow.org/v2beta1"} {
		t.Run(version, func(t *testing.T) {
			db, _, jobStore := initializeDBAndStore()
			defer db.Close()

			job, err := jobStore.GetJob("1")
			require.NoError(t, err)
			job.UUID = "status-only"
			job.ServiceAccount = "authorized-runner"
			job.Parameters = `[{"name":"command","value":"authorized"}]`
			job.RuntimeConfig.Parameters = `{"command":"authorized"}`
			job.PipelineRoot = "s3://authorized-root"
			job.PipelineSpecManifest = "authorized pipeline"
			job.WorkflowSpecManifest = "authorized workflow"
			job.PluginsInputString = testLargeTextPtr(`{"plugin":{"command":"authorized"}}`)
			_, err = jobStore.CreateJob(job)
			require.NoError(t, err)
			before, err := jobStore.GetJob(job.UUID)
			require.NoError(t, err)

			swf := util.NewScheduledWorkflow(&swfapi.ScheduledWorkflow{
				TypeMeta: metav1.TypeMeta{APIVersion: version, Kind: "ScheduledWorkflow"},
				ObjectMeta: metav1.ObjectMeta{
					UID:       "status-only",
					Name:      "modified-name",
					Namespace: "modified-namespace",
				},
				Spec: swfapi.ScheduledWorkflowSpec{
					Enabled:        false,
					ServiceAccount: "modified-runner",
					ExperimentId:   "modified-experiment",
					PipelineId:     "modified-pipeline",
					MaxConcurrency: util.Int64Pointer(200),
					NoCatchup:      util.BoolPointer(true),
					Workflow: &swfapi.WorkflowResource{
						Parameters:   []swfapi.Parameter{{Name: "command", Value: `"modified"`}},
						PipelineRoot: "s3://modified-root",
					},
					Trigger: swfapi.Trigger{
						PeriodicSchedule: &swfapi.PeriodicSchedule{IntervalSecond: 999},
					},
				},
				Status: swfapi.ScheduledWorkflowStatus{
					Conditions: []swfapi.ScheduledWorkflowCondition{{
						Type:   swfapi.ScheduledWorkflowDisabled,
						Status: corev1.ConditionTrue,
					}},
				},
			})

			require.NoError(t, jobStore.UpdateJobStatus(swf))
			after, err := jobStore.GetJob(job.UUID)
			require.NoError(t, err)
			before.Conditions = "DISABLED"
			before.UpdatedAtInSec++
			assert.Equal(t, before, after, "reports must only change observed status and its timestamp")
		})
	}
}

func TestUpdateJobStatus_RecordNotFound(t *testing.T) {
	db, _, jobStore := initializeDBAndStore()
	defer db.Close()
	swf := util.NewScheduledWorkflow(&swfapi.ScheduledWorkflow{
		ObjectMeta: metav1.ObjectMeta{UID: "unknown", Name: "unknown", Namespace: "n1"},
	})

	err := jobStore.UpdateJobStatus(swf)
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, err.(*util.UserError).ExternalStatusCode())
}

func TestUpdateJob_MostlyEmptySpec(t *testing.T) {
	db, _, jobStore := initializeDBAndStore()
	defer db.Close()

	jobExpected := &model.Job{
		UUID:        "1",
		DisplayName: "pp 1",
		K8SName:     "pp1",
		Namespace:   "n1",
		PipelineSpec: model.PipelineSpec{
			PipelineId:   DefaultFakePipelineIdTwo,
			PipelineName: "p1",
		},
		Conditions: "ready",
		Enabled:    true,
		Trigger: model.Trigger{
			PeriodicSchedule: model.PeriodicSchedule{
				PeriodicScheduleStartTimeInSec: util.Int64Pointer(1),
				PeriodicScheduleEndTimeInSec:   util.Int64Pointer(2),
				IntervalSecond:                 util.Int64Pointer(3),
			},
		},
		CreatedAtInSec: 1,
		UpdatedAtInSec: 1,
		ExperimentId:   defaultFakeExpId,
	}

	job, err := jobStore.GetJob("1")
	assert.Nil(t, err)
	assert.Equal(t, jobExpected.ToV2(), job.ToV2())

	swf := util.NewScheduledWorkflow(&swfapi.ScheduledWorkflow{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "MY_NAME",
			Namespace: "n1",
			UID:       "1",
		},
	})

	err = jobStore.UpdateJob(swf)
	assert.Nil(t, err)

	jobExpected = &model.Job{
		UUID:           "1",
		DisplayName:    "pp 1",
		K8SName:        "MY_NAME",
		Namespace:      "n1",
		Enabled:        false,
		Conditions:     "STATUS_UNSPECIFIED",
		CreatedAtInSec: 1,
		UpdatedAtInSec: 3,
		PipelineSpec: model.PipelineSpec{
			PipelineId:   DefaultFakePipelineIdTwo,
			PipelineName: "p1",
		},
		Trigger: model.Trigger{
			CronSchedule: model.CronSchedule{
				CronScheduleStartTimeInSec: nil,
				CronScheduleEndTimeInSec:   nil,
				Cron:                       util.StringPointer(""),
			},
			PeriodicSchedule: model.PeriodicSchedule{
				PeriodicScheduleStartTimeInSec: nil,
				PeriodicScheduleEndTimeInSec:   nil,
				IntervalSecond:                 util.Int64Pointer(0),
			},
		},
		ExperimentId: defaultFakeExpId,
	}

	job, err = jobStore.GetJob("1")
	assert.Nil(t, err)
	assert.Equal(t, jobExpected.ToV2(), job.ToV2())
}

func TestChangeJobModeAtGeneration_JobAlreadyDeleted(t *testing.T) {
	db, _, store := initializeDBAndStore()
	defer db.Close()
	require.NoError(t, store.DeleteJob("1"))
	err := store.ChangeJobModeAtGeneration("1", true, 3)
	require.True(t, util.IsUserErrorCodeMatch(err, codes.NotFound), "unexpected error: %v", err)
}

func TestUpdateJob_RecordNotFound(t *testing.T) {
	db, _, jobStore := initializeDBAndStore()
	defer db.Close()

	swf := util.NewScheduledWorkflow(&swfapi.ScheduledWorkflow{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "MY_NAME",
			Namespace: "MY_NAMESPACE",
			UID:       "UNKNOWN_UID",
		},
	})

	err := jobStore.UpdateJob(swf)
	assert.NotNil(t, err)
	assert.Contains(t, err.(*util.UserError).ExternalMessage(), "There is no job")
	assert.Equal(t, err.(*util.UserError).ExternalStatusCode(), codes.InvalidArgument)
}

func TestUpdateJob_InternalError(t *testing.T) {
	db, _, jobStore := initializeDBAndStore()
	db.Close()
	swf := util.NewScheduledWorkflow(&swfapi.ScheduledWorkflow{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "MY_NAME",
			Namespace: "MY_NAMESPACE",
			UID:       "UNKNOWN_UID",
		},
	})

	err := jobStore.UpdateJob(swf)
	assert.NotNil(t, err)
	assert.Contains(t, err.(*util.UserError).ExternalMessage(), "Internal Server Error")
	assert.Contains(t, err.(*util.UserError).Error(), "database is closed")
	assert.Equal(t, err.(*util.UserError).ExternalStatusCode(), codes.Internal)
}

func TestDeleteJob(t *testing.T) {
	db, testDialect, jobStore := initializeDBAndStore()
	defer db.Close()
	seedLegacyResourceReferences(t, db, testDialect, &model.ResourceReference{
		ResourceUUID: "1", ResourceType: model.JobResourceType,
		ReferenceUUID: defaultFakeExpId, ReferenceType: model.ExperimentResourceType,
		Relationship: model.OwnerRelationship,
	})
	resourceReferenceStore := NewResourceReferenceStore(db, nil, testDialect)
	// Check resource reference exists
	r, err := resourceReferenceStore.GetResourceReference("1", model.JobResourceType, model.ExperimentResourceType)
	assert.Nil(t, err)
	assert.Equal(t, r.ReferenceUUID, defaultFakeExpId)

	// Delete job
	err = jobStore.DeleteJob("1")
	assert.Nil(t, err)
	_, err = jobStore.GetJob("1")
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "Job 1 not found")

	// Check resource reference deleted
	_, err = resourceReferenceStore.GetResourceReference("1", model.JobResourceType, model.ExperimentResourceType)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestDeleteJob_InternalError(t *testing.T) {
	db, _, jobStore := initializeDBAndStore()
	defer db.Close()

	db.Close()

	err := jobStore.DeleteJob("1")
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode(),
		"Expected delete job to return internal error")
}

func TestJobAPIFieldMap(t *testing.T) {
	for _, modelField := range (&model.Job{}).APIToModelFieldMap() {
		assert.Contains(t, jobColumns, modelField)
	}
}

// TestBuildSelectJobsQuery_PgxPlaceholder verifies that buildSelectJobsQuery
// produces well-formed $N placeholders for the pgx dialect, with no bare ?
// and no duplicate numbering.
//
// This test encodes three invariants of the squirrel placeholder contract:
//  1. No bare ? in the final SQL (Dollar conversion covers all sub-queries,
//     including those nested via FromSelect inside addResourceReferences).
//  2. $N numbers are globally sequential with no gaps or duplicates. If any
//     sub-builder inside addResourceReferences used Dollar format prematurely,
//     its own ?s would become $1,$2 before the outer scan runs,
//     producing duplicate $1 in the final SQL — caught here by exact string match.
//  3. args length == max N, and each arg value is in the correct position
//     (caught by exact args slice match).
//
// Background: squirrel's aliasExpr.ToSql() (used by FromSelect) calls each
// sub-builder's own ToSql() independently. If any sub-builder uses Dollar format,
// it replaces its own ?s with $1,$2 before the outer builder runs, causing
// duplicate $1 numbering and mismatched args. The fix is to defer Dollar conversion
// to the outermost ToSql() call in buildSelectJobsQuery.
//
// Why not an integration test? Existing CI tests run against SQLite, which uses
// Question format and never exercises the pgx Dollar path. This unit test is the
// only gate that catches placeholder bugs before they reach a real PostgreSQL
// instance.
func TestBuildSelectJobsQuery_PgxPlaceholder(t *testing.T) {
	// Use initializeDBAndStore to get a fully wired store (SQLite DB + time/UUID fakes),
	// then swap its dialect to pgx. buildSelectJobsQuery only generates SQL — it does
	// not execute — so the underlying SQLite connection is never used in this test.
	db, _, jobStore := initializeDBAndStore()
	defer db.Close()
	jobStore.dbDialect = dialect.NewDBDialect("pgx")

	filterContext := &model.FilterContext{
		ReferenceKey: &model.ReferenceKey{
			Type: model.ExperimentResourceType,
			ID:   "exp-123",
		},
	}
	opts, err := list.NewOptions(&model.Job{}, 10, "name", nil)
	assert.Nil(t, err)

	sqlStr, args, err := jobStore.buildSelectJobsQuery(false, opts, filterContext, nil)
	assert.Nil(t, err)

	// Exact SQL match catches all three invariants simultaneously:
	//   1. No bare ? (Dollar conversion covered all sub-queries including those nested
	//      via FromSelect inside addResourceReferences).
	//   2. $N numbers are globally sequential — if addResourceReferences used Dollar
	//      format prematurely its $1 would appear twice in the output.
	//   3. args are in the correct order and count.
	expectedSQL := `SELECT "jobs".*, '[' || COALESCE((SELECT string_agg("r"."Payload", ',') FROM "resource_references" AS "r" WHERE "r"."ResourceType"='Job' AND "r"."ResourceUUID" = "jobs"."UUID"), '') || ']' AS "refs", "rrs"."Generation" AS "DesiredGeneration", "rrs"."ObservedGeneration" AS "ObservedGeneration", "rrs"."ObservedEnabled" AS "ObservedEnabled", "rra"."Ready" AS "AdoptionReady" FROM (SELECT "UUID", "DisplayName", "Name", "Namespace", "ServiceAccount", "Description", "MaxConcurrency", "NoCatchup", "CreatedAtInSec", "UpdatedAtInSec", "Enabled", "CronScheduleStartTimeInSec", "CronScheduleEndTimeInSec", "Schedule", "PeriodicScheduleStartTimeInSec", "PeriodicScheduleEndTimeInSec", "IntervalSecond", "PipelineId", "PipelineName", "PipelineSpecManifest", "WorkflowSpecManifest", "Parameters", "Conditions", "RuntimeParameters", "PipelineRoot", "EnableCaching", "ExperimentUUID", "PipelineVersionId", "PluginsInput" FROM "jobs" WHERE "ExperimentUUID" = $1) AS "jobs" LEFT JOIN "recurring_run_report_states" AS "rrs" ON "rrs"."JobUUID" = "jobs"."UUID" LEFT JOIN "recurring_run_adoptions" AS "rra" ON "rra"."ID" = 'legacy-2.18:' || "jobs"."UUID" ORDER BY ("jobs"."DisplayName" IS NULL) ASC, LOWER("jobs"."DisplayName") ASC, "jobs"."UUID" ASC LIMIT 11`
	assert.Equal(t, expectedSQL, sqlStr,
		"SQL must use $N placeholders (not ?) and $1 must appear exactly once for ExperimentUUID")
	assert.Equal(t, []interface{}{"exp-123"}, args,
		"args must contain exactly the ExperimentUUID bind value at position 0 ($1)")
}

func TestCreateJobPluginsInput(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer func() { require.NoError(t, db.Close()) }()
	expStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	assert.Nil(t, err)
	experiment, err := expStore.CreateExperiment(&model.Experiment{Name: "exp1"})
	require.NoError(t, err)
	pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), testDialect)
	pipeline, err := pipelineStore.CreatePipeline(&model.Pipeline{Name: "p1"})
	require.NoError(t, err)
	jobStore := NewJobStore(db, util.NewFakeTimeForEpoch(), nil, testDialect)

	t.Run("with data round-trips", func(t *testing.T) {
		const jobUUID = "plugins-job-1"
		job := &model.Job{
			UUID:        jobUUID,
			DisplayName: "plugins job",
			K8SName:     "plugins-job",
			Namespace:   "n1",
			PipelineSpec: model.PipelineSpec{
				PipelineId:   pipeline.UUID,
				PipelineName: "p1",
			},
			CreatedAtInSec:     1,
			UpdatedAtInSec:     1,
			Enabled:            true,
			ExperimentId:       experiment.UUID,
			PluginsInputString: testLargeTextPtr(`{"mlflow":{"experiment_name":"job-exp"}}`),
		}

		created, err := jobStore.CreateJob(job.ToV2())
		require.NoError(t, err)
		require.NotNil(t, created)

		got, err := jobStore.GetJob(jobUUID)
		require.NoError(t, err)
		require.NotNil(t, got.PluginsInputString)
		assert.Equal(t, model.LargeText(`{"mlflow":{"experiment_name":"job-exp"}}`), *got.PluginsInputString)
	})

	t.Run("nil writes NULL", func(t *testing.T) {
		const jobUUID = "empty-plugins-job-1"
		job := &model.Job{
			UUID:        jobUUID,
			DisplayName: "empty plugins job",
			K8SName:     "empty-plugins-job",
			Namespace:   "n1",
			PipelineSpec: model.PipelineSpec{
				PipelineId:   pipeline.UUID,
				PipelineName: "p1",
			},
			CreatedAtInSec: 1,
			UpdatedAtInSec: 1,
			Enabled:        true,
			ExperimentId:   experiment.UUID,
		}

		created, err := jobStore.CreateJob(job.ToV2())
		require.NoError(t, err)
		require.NotNil(t, created)

		got, err := jobStore.GetJob(jobUUID)
		require.NoError(t, err)
		assert.Nil(t, got.PluginsInputString, "nil PluginsInputString should round-trip as nil")

		var pluginsInput sql.NullString
		row := db.QueryRow("SELECT PluginsInput FROM jobs WHERE UUID = ?", jobUUID)
		err = row.Scan(&pluginsInput)
		require.NoError(t, err)
		assert.False(t, pluginsInput.Valid, "PluginsInput column should be NULL, not empty string")
	})
}

func TestListJobs_WithTagFilter(t *testing.T) {
	db, _, jobStore := initializeDBAndStore()
	defer db.Close()

	job := &model.Job{
		UUID:        "4",
		DisplayName: "pp 4",
		K8SName:     "pp4",
		Namespace:   "n1",
		Enabled:     true,
		Tags:        map[string]string{"env": "prod"},
		Trigger: model.Trigger{
			PeriodicSchedule: model.PeriodicSchedule{
				PeriodicScheduleStartTimeInSec: util.Int64Pointer(1),
				PeriodicScheduleEndTimeInSec:   util.Int64Pointer(2),
				IntervalSecond:                 util.Int64Pointer(3),
			},
		},
		PipelineSpec: model.PipelineSpec{
			PipelineId:   DefaultFakePipelineIdTwo,
			PipelineName: "p1",
		},
		Conditions:     "ready",
		CreatedAtInSec: 4,
		UpdatedAtInSec: 4,
		ExperimentId:   defaultFakeExpId,
	}
	_, err := jobStore.CreateJob(job.ToV2())
	assert.Nil(t, err)

	gotJob, err := jobStore.GetJob("4")
	assert.Nil(t, err)
	assert.Equal(t, map[string]string{"env": "prod"}, gotJob.Tags)

	opts, err := list.NewOptions(&model.Job{}, 10, "name", nil)
	assert.Nil(t, err)
	jobs, totalSize, _, err := jobStore.ListJobs(&model.FilterContext{}, opts, map[string]string{"env": "prod"})
	assert.Nil(t, err)
	assert.Equal(t, 1, totalSize)
	require.Len(t, jobs, 1)
	assert.Equal(t, "4", jobs[0].UUID)
	assert.Equal(t, map[string]string{"env": "prod"}, jobs[0].Tags)

	jobs, totalSize, _, err = jobStore.ListJobs(&model.FilterContext{}, opts, map[string]string{"env": "staging"})
	assert.Nil(t, err)
	assert.Equal(t, 0, totalSize)
	assert.Equal(t, 0, len(jobs))
}
