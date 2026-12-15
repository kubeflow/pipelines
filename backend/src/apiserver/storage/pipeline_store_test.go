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
	"context"
	"strings"
	"testing"
	"time"

	sq "github.com/Masterminds/squirrel"
	api "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/filter"
	"github.com/kubeflow/pipelines/backend/src/apiserver/list"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
)

func createPipelineV1(name string) *model.Pipeline {
	return &model.Pipeline{
		Name:   name,
		Status: model.PipelineReady,
	}
}

func createPipeline(name string, description string, namespace string) *model.Pipeline {
	return &model.Pipeline{
		Name:        name,
		Description: model.LargeText(description),
		Status:      model.PipelineReady,
		Namespace:   namespace,
	}
}

func createPipelineVersion(pipelineId string, name string, description string, url string, pipelineSpec string, pipelineSpecURI string) *model.PipelineVersion {
	return &model.PipelineVersion{
		Name:            name,
		Parameters:      `[{"Name": "param1"}]`,
		PipelineId:      pipelineId,
		CodeSourceUrl:   url,
		Description:     model.LargeText(description),
		Status:          model.PipelineVersionReady,
		PipelineSpec:    model.LargeText(pipelineSpec),
		PipelineSpecURI: model.LargeText(pipelineSpecURI),
	}
}

func TestListPipelinesAndVersions_FilterOutNotReady(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	// Create pipelines
	p1 := createPipelineV1("pipeline1")
	p2 := createPipelineV1("pipeline2")
	p3 := createPipeline("pipeline3", "pipeline three", "user2")

	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil)
	_p1, err := pipelineStore.CreatePipeline(p1)
	assert.Nil(t, err)
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil)
	_p2, err := pipelineStore.CreatePipeline(p2)
	assert.Nil(t, err)
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdThree, nil)
	_p3, err := pipelineStore.CreatePipeline(p3)
	assert.Nil(t, err)

	expectedPipeline1 := &model.Pipeline{
		UUID:           DefaultFakePipelineId,
		CreatedAtInSec: _p1.CreatedAtInSec,
		Name:           "pipeline1",
		Status:         model.PipelineReady,
	}
	expectedPipeline2 := &model.Pipeline{
		UUID:           DefaultFakePipelineIdTwo,
		CreatedAtInSec: _p2.CreatedAtInSec,
		Name:           "pipeline2",
		Status:         model.PipelineReady,
	}
	expectedPipeline3 := &model.Pipeline{
		UUID:           DefaultFakePipelineIdThree,
		CreatedAtInSec: _p3.CreatedAtInSec,
		Name:           "pipeline3",
		Status:         model.PipelineReady,
		Description:    "pipeline three",
		Namespace:      "user2",
	}

	pipelinesExpected := []*model.Pipeline{expectedPipeline1, expectedPipeline2, expectedPipeline3}
	opts, err := list.NewOptions(&model.Pipeline{}, 10, "id", nil)
	assert.Nil(t, err)

	pipelines, totalSize, nextPageToken, err := pipelineStore.ListPipelines(&model.FilterContext{}, opts, nil)
	assert.Nil(t, err)
	assert.Equal(t, "", nextPageToken)
	assert.Equal(t, 3, totalSize)
	assert.Equal(t, pipelinesExpected, pipelines)

	// Create pipeline versions
	pv1 := createPipelineVersion(_p1.UUID, "pipeline1 v1", "pipeline one v1", "url://foo/bar/p1/v1", "yaml:file", "uri://p1.yaml")
	pv2 := createPipelineVersion(_p2.UUID, "pipeline2 v1", "pipeline two v1", "url://foo/bar/p2/v1", "yaml:file", "uri://p2.yaml")
	pv3 := createPipelineVersion(_p3.UUID, "pipeline3 v1", "pipeline three v1", "url://foo/bar/p3/v1", "yaml:file", "uri://p3.yaml")
	pv4 := createPipelineVersion(_p3.GetFieldValue("UUID").(string), "pipeline3 v2", "pipeline three v2", "url://foo/bar/p3/v2", "yaml:file", "uri://p4.yaml")

	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdFour, nil)
	_pv1, err := pipelineStore.CreatePipelineVersion(pv1)
	assert.Nil(t, err)
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdFive, nil)
	_pv2, err := pipelineStore.CreatePipelineVersion(pv2)
	assert.Nil(t, err)
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdSix, nil)
	_pv3, err := pipelineStore.CreatePipelineVersion(pv3)
	assert.Nil(t, err)
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdSeven, nil)
	_pv4, err := pipelineStore.CreatePipelineVersion(pv4)
	assert.Nil(t, err)

	expectedPipelineVersion1 := &model.PipelineVersion{
		UUID:            DefaultFakePipelineIdFour,
		CreatedAtInSec:  _pv1.CreatedAtInSec,
		PipelineId:      _pv1.PipelineId,
		Name:            "pipeline1 v1",
		Parameters:      `[{"Name": "param1"}]`,
		Description:     "pipeline one v1",
		CodeSourceUrl:   "url://foo/bar/p1/v1",
		Status:          model.PipelineVersionReady,
		PipelineSpec:    "yaml:file",
		PipelineSpecURI: "uri://p1.yaml",
	}
	expectedPipelineVersion2 := &model.PipelineVersion{
		UUID:            DefaultFakePipelineIdFive,
		CreatedAtInSec:  _pv2.CreatedAtInSec,
		PipelineId:      _pv2.PipelineId,
		Name:            "pipeline2 v1",
		Parameters:      `[{"Name": "param1"}]`,
		Description:     "pipeline two v1",
		CodeSourceUrl:   "url://foo/bar/p2/v1",
		Status:          model.PipelineVersionReady,
		PipelineSpec:    "yaml:file",
		PipelineSpecURI: "uri://p2.yaml",
	}
	expectedPipelineVersion3 := &model.PipelineVersion{
		UUID:            DefaultFakePipelineIdSix,
		CreatedAtInSec:  _pv3.CreatedAtInSec,
		PipelineId:      _pv3.PipelineId,
		Name:            "pipeline3 v1",
		Parameters:      `[{"Name": "param1"}]`,
		Description:     "pipeline three v1",
		CodeSourceUrl:   "url://foo/bar/p3/v1",
		Status:          model.PipelineVersionReady,
		PipelineSpec:    "yaml:file",
		PipelineSpecURI: "uri://p3.yaml",
	}
	expectedPipelineVersion4 := &model.PipelineVersion{
		UUID:            DefaultFakePipelineIdSeven,
		CreatedAtInSec:  _pv4.CreatedAtInSec,
		PipelineId:      _pv4.PipelineId,
		Name:            "pipeline3 v2",
		Parameters:      `[{"Name": "param1"}]`,
		Description:     "pipeline three v2",
		CodeSourceUrl:   "url://foo/bar/p3/v2",
		Status:          model.PipelineVersionReady,
		PipelineSpec:    "yaml:file",
		PipelineSpecURI: "uri://p4.yaml",
	}

	pipelinesVersionsExpected1 := []*model.PipelineVersion{expectedPipelineVersion1}
	pipelinesVersionsExpected2 := []*model.PipelineVersion{expectedPipelineVersion2}
	pipelinesVersionsExpected3 := []*model.PipelineVersion{expectedPipelineVersion3, expectedPipelineVersion4}
	opts2, err := list.NewOptions(&model.PipelineVersion{}, 10, "id", nil)
	assert.Nil(t, err)

	pipelineVersions, totalSize, nextPageToken, err := pipelineStore.ListPipelineVersions(_p1.UUID, opts2, nil)
	assert.Nil(t, err)
	assert.Equal(t, "", nextPageToken)
	assert.Equal(t, 1, totalSize)
	assert.Equal(t, pipelinesVersionsExpected1, pipelineVersions)

	pipelineVersions, totalSize, nextPageToken, err = pipelineStore.ListPipelineVersions(_p2.UUID, opts2, nil)
	assert.Nil(t, err)
	assert.Equal(t, "", nextPageToken)
	assert.Equal(t, 1, totalSize)
	assert.Equal(t, pipelinesVersionsExpected2, pipelineVersions)

	pipelineVersions, totalSize, nextPageToken, err = pipelineStore.ListPipelineVersions(_p3.UUID, opts2, nil)
	assert.Nil(t, err)
	assert.Equal(t, "", nextPageToken)
	assert.Equal(t, 2, totalSize)
	assert.Equal(t, pipelinesVersionsExpected3, pipelineVersions)
}

func TestScheduleSynchronizationLookupsCancelWhileWaitingForConnection(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	store := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewUUIDGenerator(), testDialect)
	jobs := NewJobStore(db, util.NewFakeTimeForEpoch(), store, testDialect)
	db.SetMaxOpenConns(1)
	for name, lookup := range map[string]func(context.Context) error{
		"pipeline": func(ctx context.Context) error { _, err := store.GetPipelineName(ctx, "id"); return err },
		"version":  func(ctx context.Context) error { _, err := store.GetPipelineVersionName(ctx, "id"); return err },
		"job":      func(ctx context.Context) error { _, err := jobs.GetJobWithContext(ctx, "id"); return err },
		"state":    func(ctx context.Context) error { _, err := jobs.GetRecurringRunStateWithContext(ctx, "id"); return err },
	} {
		t.Run(name, func(t *testing.T) {
			conn, err := db.Conn(context.Background())
			require.NoError(t, err)
			defer conn.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			waits := db.Stats().WaitCount
			go func() {
				done <- lookup(ctx)
			}()
			require.Eventually(t, func() bool { return db.Stats().WaitCount > waits }, time.Second, time.Millisecond)
			cancel()
			select {
			case err := <-done:
				require.ErrorIs(t, err, context.Canceled)
			case <-time.After(time.Second):
				t.Fatal("lookup was still waiting for the database after cancellation")
			}
		})
	}
}

func TestGetPipeline(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)
	pipelineStore.CreatePipeline(createPipelineV1("pipeline1"))
	pipelineExpected := model.Pipeline{
		UUID:           DefaultFakePipelineId,
		CreatedAtInSec: 1,
		Name:           "pipeline1",
		Status:         model.PipelineReady,
	}

	pipeline, err := pipelineStore.GetPipeline(DefaultFakePipelineId)
	assert.Nil(t, err)
	assert.Equal(t, pipelineExpected, *pipeline, "Got unexpected pipeline")
}

func TestGetPipeline_NotFound_Creating(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)
	pipelineStore.CreatePipeline(
		&model.Pipeline{
			Name:   "pipeline3",
			Status: model.PipelineCreating,
		},
	)

	_, err := pipelineStore.GetPipeline(DefaultFakePipelineId)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode(),
		"Expected get pipeline to return not found")
}

func TestGetPipeline_NotFoundError(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	_, err := pipelineStore.GetPipeline(DefaultFakePipelineId)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode(),
		"Expected get pipeline to return not found")
}

func TestGetPipeline_InternalError(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)
	db.Close()
	_, err := pipelineStore.GetPipeline("123")
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode(),
		"Expected get pipeline to return internal error")
}

func TestGetPipelineByNameAndNamespace(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)
	p := createPipelineV1("pipeline1")
	p.Namespace = "ns1"
	resPipeline, err := pipelineStore.CreatePipeline(p)
	assert.Nil(t, err)
	pipeline, err := pipelineStore.GetPipelineByNameAndNamespace("pipeline1", "ns1")
	assert.Nil(t, err)
	assert.Equal(t, resPipeline, pipeline)
}

// TestGetPipelineByNameAndNamespace_CaseInsensitive guards the read-path
// half of the fix from
// https://github.com/kubeflow/pipelines/pull/12379#discussion_r3936849356:
// once creation enforces LOWER(Name) uniqueness within a namespace, exact-
// name lookups must use the same case-insensitive equivalence, otherwise a
// lookup for "foo" would not find a record stored as "Foo".
func TestGetPipelineByNameAndNamespace_CaseInsensitive(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)
	p := createPipelineV1("Foo")
	p.Namespace = "ns1"
	resPipeline, err := pipelineStore.CreatePipeline(p)
	assert.Nil(t, err)
	pipeline, err := pipelineStore.GetPipelineByNameAndNamespace("foo", "ns1")
	assert.Nil(t, err)
	assert.Equal(t, resPipeline, pipeline)
}

func TestGetPipelineByNameAndNamespace_NotFound(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)
	p := createPipelineV1("pipeline1")
	p.Namespace = "ns1"
	_, err := pipelineStore.CreatePipeline(p)
	assert.Nil(t, err)
	_, err = pipelineStore.GetPipelineByNameAndNamespace(p.Name, "wrong_namespace")
	assert.NotNil(t, err)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode(),
		"Failed to get pipeline by name and namespace")
}

func TestGetPipelineByNameAndNamespace_Isolation(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	store := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewUUIDGenerator(), testDialect)

	seed := func(name, namespace string) *model.Pipeline {
		t.Helper()
		pipeline, err := store.CreatePipeline(createPipeline(name, "", namespace))
		require.NoError(t, err)
		_, err = store.CreatePipelineVersion(createPipelineVersion(pipeline.UUID, "v1", "", "", "", ""))
		require.NoError(t, err)
		return pipeline
	}
	// The fake clock advances on each creation, so the private pipeline and
	// its version would win an unscoped lookup over the shared pipeline.
	shared := seed("Same-Name", "")
	tenantA := seed("Same-Name", "tenant-a")
	tenantB := seed("Same-Name", "tenant-b")
	dash := seed("dash-name", model.NoNamespace)
	seed("private-only", "tenant-a")

	for _, tc := range []struct {
		name         string
		pipelineName string
		namespace    string
		wantPipeline *model.Pipeline
	}{
		{name: "omitted namespace excludes private-only pipeline", pipelineName: "private-only"},
		{name: "shared wins over newer private namesakes", pipelineName: "same-name", wantPipeline: shared},
		{name: "explicit tenant a", pipelineName: "same-name", namespace: "tenant-a", wantPipeline: tenantA},
		{name: "explicit tenant b", pipelineName: "same-name", namespace: "tenant-b", wantPipeline: tenantB},
		{name: "unknown namespace has no fallback", pipelineName: "same-name", namespace: "missing"},
		{name: "explicit dash namespace", pipelineName: "dash-name", namespace: model.NoNamespace, wantPipeline: dash},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pipeline *model.Pipeline
			var err error
			pipeline, err = store.GetPipelineByNameAndNamespace(tc.pipelineName, tc.namespace)
			if tc.wantPipeline == nil {
				require.Error(t, err)
				assert.True(t, util.IsUserErrorCodeMatch(err, codes.NotFound), "%v", err)
				assert.Nil(t, pipeline)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, pipeline)
			assert.Equal(t, tc.wantPipeline.UUID, pipeline.UUID)
			assert.Equal(t, tc.wantPipeline.Namespace, pipeline.Namespace)

		})
	}
}

func TestPipelineStore_CreatePipelineAndPipelineVersion(t *testing.T) {
	tests := []struct {
		name                string
		p                   *model.Pipeline
		pv                  *model.PipelineVersion
		wantPipeline        *model.Pipeline
		wantPipelineVersion *model.PipelineVersion
		wantErr             bool
		errMsg              string
	}{
		{
			"Valid - pipeline v2",
			&model.Pipeline{
				Name:        "pipeline v2",
				Description: "pipeline two",
				Namespace:   "user1",
			},
			&model.PipelineVersion{
				Name:            "pipeline v2 version 1",
				Description:     "pipeline v2 version description",
				CodeSourceUrl:   "gs://my-bucket/pipeline_v2.py",
				PipelineSpec:    model.LargeText(v2SpecHelloWorld),
				PipelineSpecURI: "pipeline_version_two.yaml",
			},
			&model.Pipeline{
				UUID:           DefaultFakePipelineIdTwo,
				CreatedAtInSec: 3,
				Name:           "pipeline v2",
				Description:    "pipeline two",
				Namespace:      "user1",
				Status:         model.PipelineCreating,
			},
			&model.PipelineVersion{
				UUID:            DefaultFakePipelineIdTwo,
				CreatedAtInSec:  4,
				Name:            "pipeline v2 version 1",
				Description:     "pipeline v2 version description",
				PipelineId:      DefaultFakePipelineIdTwo,
				Status:          model.PipelineVersionCreating,
				CodeSourceUrl:   "gs://my-bucket/pipeline_v2.py",
				PipelineSpec:    model.LargeText(v2SpecHelloWorld),
				PipelineSpecURI: "pipeline_version_two.yaml",
			},
			false,
			"",
		},
		{
			"Valid - pipeline v1",
			&model.Pipeline{
				Name:        "pipeline v1",
				Description: "pipeline one",
				Parameters:  `[{"name":"param1","value":"one"},{"name":"param2","value":"two"}]`,
			},
			&model.PipelineVersion{
				Name:            "pipeline v1 version 1",
				Parameters:      `[{"name":"param1","value":"one"},{"name":"param2","value":"two"}]`,
				Description:     "pipeline v1 version description",
				CodeSourceUrl:   "gs://my-bucket/pipeline_v1.py",
				PipelineSpec:    model.LargeText(v1SpecHelloWorld),
				PipelineSpecURI: "pipeline_version_one.yaml",
			},
			&model.Pipeline{
				UUID:           DefaultFakePipelineIdTwo,
				CreatedAtInSec: 3,
				Name:           "pipeline v1",
				Description:    "pipeline one",
				Parameters:     `[{"name":"param1","value":"one"},{"name":"param2","value":"two"}]`,
				Status:         model.PipelineCreating,
			},
			&model.PipelineVersion{
				UUID:            DefaultFakePipelineIdTwo,
				CreatedAtInSec:  4,
				PipelineId:      DefaultFakePipelineIdTwo,
				Name:            "pipeline v1 version 1",
				Parameters:      `[{"name":"param1","value":"one"},{"name":"param2","value":"two"}]`,
				Description:     "pipeline v1 version description",
				Status:          model.PipelineVersionCreating,
				CodeSourceUrl:   "gs://my-bucket/pipeline_v1.py",
				PipelineSpec:    model.LargeText(v1SpecHelloWorld),
				PipelineSpecURI: "pipeline_version_one.yaml",
			},
			false,
			"",
		},
		{
			"Invalid - duplicate pipeline v2",
			&model.Pipeline{
				Name:        "default pipeline",
				Description: "pipeline three",
				Namespace:   "kubeflow",
			},
			&model.PipelineVersion{
				Name:            "pipeline version three",
				Description:     "pipeline version three description",
				CodeSourceUrl:   "gs://my-bucket/pipeline_v2.py",
				PipelineSpec:    model.LargeText(v2SpecHelloWorld),
				PipelineSpecURI: "pipeline_version_two.yaml",
			},
			nil,
			nil,
			true,
			"Failed to create a new pipeline. The name default pipeline already exists",
		},
		{
			"Valid - duplicate pipeline version v2",
			&model.Pipeline{
				Name:        "pipeline three",
				Description: "pipeline three",
				Namespace:   "kubeflow",
			},
			&model.PipelineVersion{
				Name:            "default version",
				Description:     "default version description",
				CodeSourceUrl:   "gs://my-bucket/pipeline_v2.py",
				PipelineSpec:    model.LargeText(v2SpecHelloWorld),
				PipelineSpecURI: "pipeline_version_two.yaml",
			},
			&model.Pipeline{
				UUID:           DefaultFakePipelineIdTwo,
				CreatedAtInSec: 3,
				Name:           "pipeline three",
				Description:    "pipeline three",
				Namespace:      "kubeflow",
				Status:         model.PipelineCreating,
			},
			&model.PipelineVersion{
				UUID:            DefaultFakePipelineIdTwo,
				CreatedAtInSec:  4,
				PipelineId:      DefaultFakePipelineIdTwo,
				Name:            "default version",
				Description:     "default version description",
				Status:          model.PipelineVersionCreating,
				CodeSourceUrl:   "gs://my-bucket/pipeline_v2.py",
				PipelineSpec:    model.LargeText(v2SpecHelloWorld),
				PipelineSpecURI: "pipeline_version_two.yaml",
			},
			false,
			"",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, testDialect := NewFakeDBOrFatal()
			pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)
			// Create a default pipeline
			pipelineStore.CreatePipeline(
				&model.Pipeline{
					Name:      "default pipeline",
					Namespace: "kubeflow",
					Status:    model.PipelineReady,
				})
			// Create a default version
			pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil)
			pipelineStore.CreatePipelineVersion(
				&model.PipelineVersion{
					Name:       "default version",
					Parameters: `[{"Name":"param3","value":"three"}]`,
					PipelineId: DefaultFakePipelineId,
					Status:     model.PipelineVersionReady,
				},
			)
			pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil)

			gotPipeline, gotPipelineVersion, err := pipelineStore.CreatePipelineAndPipelineVersion(tt.p, tt.pv)
			if tt.wantErr {
				assert.NotNil(t, err)
				assert.Nil(t, gotPipeline)
				assert.Nil(t, gotPipelineVersion)
				assert.Contains(t, err.Error(), tt.errMsg)
			} else {
				assert.Nil(t, err)
				assert.Equal(t, tt.wantPipeline, gotPipeline)
				assert.Equal(t, tt.wantPipelineVersion, gotPipelineVersion)
			}
			db.Close()
		})
	}
}

func TestCreatePipeline(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)
	pipelineExpected := createPipeline("pipeline1", "pipeline one", "user1")
	pipelineExpected.UUID = DefaultFakePipelineId
	pipelineExpected.CreatedAtInSec = 1
	pipelineActual, err := pipelineStore.CreatePipeline(pipelineExpected)
	assert.Nil(t, err)
	assert.Equal(t, pipelineExpected, pipelineActual, "Got unexpected pipeline")
}

func TestCreatePipeline_DuplicateKey(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	pipeline := createPipelineV1("pipeline1")
	_, err := pipelineStore.CreatePipeline(pipeline)
	assert.Nil(t, err)
	_, err = pipelineStore.CreatePipeline(pipeline)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "The name pipeline1 already exist")
}

// TestCreatePipeline_CaseVariantDuplicateRejected guards the scoped
// case-insensitive uniqueness fix requested in
// https://github.com/kubeflow/pipelines/pull/12379#discussion_r3936849356.
// See the identical rationale on
// TestCreateExperiment_CaseVariantDuplicateRejected in experiment_store_test.go
// for why this builds the index directly against the SQLite fake DB instead
// of exercising client_manager.createExpressionIndexes (pgx-only, no real
// PostgreSQL connection available in this test package).
func TestCreatePipeline_CaseVariantDuplicateRejected(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	_, err := db.Exec(`CREATE UNIQUE INDEX idx_pipelines_lower_name_namespace_uniq ON pipelines (LOWER(Name), Namespace)`)
	require.NoError(t, err)

	pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)
	_, err = pipelineStore.CreatePipeline(createPipeline("Foo", "", "ns1"))
	assert.Nil(t, err)

	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil)
	_, err = pipelineStore.CreatePipeline(createPipeline("foo", "", "ns1"))
	require.Error(t, err)
	assert.Equal(t, codes.AlreadyExists, err.(*util.UserError).ExternalStatusCode())
}

func TestCreatePipeline_InternalServerError(t *testing.T) {
	pipeline := &model.Pipeline{
		Name: "Pipeline123",
	}
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)
	db.Close()

	_, err := pipelineStore.CreatePipeline(pipeline)
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode(),
		"Expected create pipeline to return error")
}

func TestDeletePipeline(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)
	_, err := pipelineStore.CreatePipeline(createPipelineV1("pipeline1"))
	assert.Nil(t, err)
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil)
	p2, err := pipelineStore.CreatePipeline(createPipelineV1("pipeline2"))
	assert.Nil(t, err)
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdThree, nil)
	_, err = pipelineStore.CreatePipeline(createPipelineV1("pipeline3"))
	assert.Nil(t, err)

	p1v1 := createPipelineVersion(defaultFakeExpId, "pipeline1/v1", "pipeline one v1", "url://pipeline1/v1", "yaml:spec", "uri://p1/v1.yaml")
	p1v2 := createPipelineVersion(defaultFakeExpId, "pipeline1/v2", "pipeline one v2", "url://pipeline1/v2", "yaml:spec", "uri://p1/v2.yaml")
	p2v1 := createPipelineVersion(DefaultFakePipelineIdTwo, "pipeline2/v1", "pipeline two v1", "url://pipeline2/v1", "yaml:spec", "uri://p2/v1.yaml")
	p2v1.PipelineId = p2.UUID

	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil)
	_, err = pipelineStore.CreatePipelineVersion(p1v1)
	assert.Nil(t, err)
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil)
	_, err = pipelineStore.CreatePipelineVersion(p1v2)
	assert.Nil(t, err)
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdThree, nil)
	_, err = pipelineStore.CreatePipelineVersion(p2v1)
	assert.Nil(t, err)

	// Delete pipeline # 2
	err = pipelineStore.DeletePipeline(DefaultFakePipelineIdTwo)
	assert.Nil(t, err)
	_, err = pipelineStore.GetPipeline(DefaultFakePipelineId)
	assert.Nil(t, err)
	_, err = pipelineStore.GetPipeline(DefaultFakePipelineIdThree)
	assert.Nil(t, err)
	_, err = pipelineStore.GetPipeline(DefaultFakePipelineIdTwo)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())
	// Check pipeline versions
	_, err = pipelineStore.GetPipelineVersion(DefaultFakePipelineId)
	assert.Nil(t, err)
	_, err = pipelineStore.GetPipelineVersion(DefaultFakePipelineIdTwo)
	assert.Nil(t, err)
	// p3, err := pipelineStore.GetPipelineVersion(DefaultFakePipelineIdThree)
	// assert.Equal(t, "", p3.PipelineId)

	// Delete pipeline # 3
	err = pipelineStore.DeletePipeline(DefaultFakePipelineIdThree)
	assert.Nil(t, err)
	_, err = pipelineStore.GetPipelineVersion(DefaultFakePipelineId)
	assert.Nil(t, err)
	_, err = pipelineStore.GetPipeline(DefaultFakePipelineIdTwo)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())
	_, err = pipelineStore.GetPipeline(DefaultFakePipelineIdThree)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())
	// Check pipeline versions
	_, err = pipelineStore.GetPipelineVersion(DefaultFakePipelineId)
	assert.Nil(t, err)
	_, err = pipelineStore.GetPipelineVersion(DefaultFakePipelineIdTwo)
	assert.Nil(t, err)
	// p3, err = pipelineStore.GetPipelineVersion(DefaultFakePipelineIdThree)
	// assert.Equal(t, "", p3.PipelineId)

	// Delete pipeline # 1
	err = pipelineStore.DeletePipeline(DefaultFakePipelineId)
	assert.Nil(t, err)
	_, err = pipelineStore.GetPipeline(DefaultFakePipelineId)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())
	_, err = pipelineStore.GetPipeline(DefaultFakePipelineIdTwo)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())
	_, err = pipelineStore.GetPipeline(DefaultFakePipelineIdThree)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())
	// Check pipeline versions
	// p3, err = pipelineStore.GetPipelineVersion(DefaultFakePipelineId)
	// assert.Equal(t, "", p3.PipelineId)
	// p3, err = pipelineStore.GetPipelineVersion(DefaultFakePipelineIdTwo)
	// assert.Equal(t, "", p3.PipelineId)
	// p3, err = pipelineStore.GetPipelineVersion(DefaultFakePipelineIdThree)
	// assert.Equal(t, "", p3.PipelineId)
}

func TestDeletePipelineError(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)
	db.Close()
	err := pipelineStore.DeletePipeline(DefaultFakePipelineId)
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode())
}

func TestUpdatePipelineStatus(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)
	pipeline, err := pipelineStore.CreatePipeline(createPipelineV1("pipeline1"))
	assert.Nil(t, err)
	pipelineExpected := model.Pipeline{
		UUID:           DefaultFakePipelineId,
		CreatedAtInSec: 1,
		Name:           "pipeline1",
		Status:         model.PipelineDeleting,
	}
	err = pipelineStore.UpdatePipelineStatus(pipeline.UUID, model.PipelineDeleting)
	assert.Nil(t, err)
	pipeline, err = pipelineStore.GetPipelineWithStatus(DefaultFakePipelineId, model.PipelineDeleting)
	assert.Nil(t, err)
	assert.Equal(t, pipelineExpected, *pipeline)
}

func TestUpdatePipelineStatusError(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)
	db.Close()
	err := pipelineStore.UpdatePipelineStatus(DefaultFakePipelineId, model.PipelineDeleting)
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode())
}

func TestCreatePipelineVersion(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect,
	)

	// Create a pipeline first.
	_, err := pipelineStore.CreatePipeline(
		createPipeline("p1", "pipeline one", "user1"),
	)
	assert.Nil(t, err)

	// Create a version under the above pipeline.
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil)
	pipelineVersion := &model.PipelineVersion{
		Name:          "pipeline_version_1",
		Parameters:    `[{"Name": "param1"}]`,
		Description:   "pipeline_version_description",
		PipelineId:    DefaultFakePipelineId,
		Status:        model.PipelineVersionCreating,
		CodeSourceUrl: "code_source_url",
	}
	pipelineVersionCreated, err := pipelineStore.CreatePipelineVersion(
		pipelineVersion,
	)

	// Check whether created pipeline version is as expected.
	pipelineVersionExpected := model.PipelineVersion{
		UUID:           DefaultFakePipelineIdTwo,
		CreatedAtInSec: 2,
		Name:           "pipeline_version_1",
		Parameters:     `[{"Name": "param1"}]`,
		Description:    "pipeline_version_description",
		Status:         model.PipelineVersionCreating,
		PipelineId:     DefaultFakePipelineId,
		CodeSourceUrl:  "code_source_url",
	}
	assert.Nil(t, err)
	assert.Equal(
		t,
		pipelineVersionExpected,
		*pipelineVersionCreated,
		"Got unexpected pipeline")
}

func TestCreatePipelineVersionNotUpdateDefaultVersion(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	// Create a pipeline first.
	pipelineStore.CreatePipeline(
		&model.Pipeline{
			Name:   "pipeline_1",
			Status: model.PipelineReady,
		})

	// Create a version under the above pipeline.
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil)
	pipelineVersion := &model.PipelineVersion{
		Name:          "pipeline_version_1",
		Parameters:    `[{"Name": "param1"}]`,
		PipelineId:    DefaultFakePipelineId,
		Status:        model.PipelineVersionCreating,
		CodeSourceUrl: "code_source_url",
	}
	pipelineVersionCreated, err := pipelineStore.CreatePipelineVersion(pipelineVersion)

	// Check whether created pipeline version is as expected.
	pipelineVersionExpected := model.PipelineVersion{
		UUID:           DefaultFakePipelineIdTwo,
		CreatedAtInSec: 2,
		Name:           "pipeline_version_1",
		Parameters:     `[{"Name": "param1"}]`,
		Status:         model.PipelineVersionCreating,
		PipelineId:     DefaultFakePipelineId,
		CodeSourceUrl:  "code_source_url",
	}
	assert.Nil(t, err)
	assert.Equal(
		t,
		pipelineVersionExpected,
		*pipelineVersionCreated,
		"Got unexpected pipeline")
}

func TestCreatePipelineVersion_DuplicateKey(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	// Create a pipeline.
	pipelineStore.CreatePipeline(
		&model.Pipeline{
			Name:   "pipeline_1",
			Status: model.PipelineReady,
		})

	// Create a version under the above pipeline.
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil)
	pipelineStore.CreatePipelineVersion(
		&model.PipelineVersion{
			Name:       "pipeline_version_1",
			Parameters: `[{"Name": "param1"}]`,
			PipelineId: DefaultFakePipelineId,
			Status:     model.PipelineVersionCreating,
		},
	)

	// Create another new version with same name.
	_, err := pipelineStore.CreatePipelineVersion(
		&model.PipelineVersion{
			Name:       "pipeline_version_1",
			Parameters: `[{"Name": "param2"}]`,
			PipelineId: DefaultFakePipelineId,
			Status:     model.PipelineVersionCreating,
		},
	)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "The name pipeline_version_1 already exist")
}

// TestCreatePipelineVersion_CaseVariantDuplicateRejected guards the scoped
// case-insensitive uniqueness fix requested in
// https://github.com/kubeflow/pipelines/pull/12379#discussion_r3936849356.
// See the identical rationale on
// TestCreateExperiment_CaseVariantDuplicateRejected in experiment_store_test.go
// for why this builds the index directly against the SQLite fake DB instead
// of exercising client_manager.createExpressionIndexes (pgx-only, no real
// PostgreSQL connection available in this test package).
func TestCreatePipelineVersion_CaseVariantDuplicateRejected(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	_, err := db.Exec(`CREATE UNIQUE INDEX idx_pipeline_versions_lower_name_pipelineid_uniq ON pipeline_versions (LOWER(Name), PipelineId)`)
	require.NoError(t, err)

	pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)
	_, err = pipelineStore.CreatePipeline(createPipelineV1("pipeline1"))
	assert.Nil(t, err)

	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil)
	_, err = pipelineStore.CreatePipelineVersion(createPipelineVersion(DefaultFakePipelineId, "Foo", "", "", "", ""))
	assert.Nil(t, err)

	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdThree, nil)
	_, err = pipelineStore.CreatePipelineVersion(createPipelineVersion(DefaultFakePipelineId, "foo", "", "", "", ""))
	require.Error(t, err)
	assert.Equal(t, codes.AlreadyExists, err.(*util.UserError).ExternalStatusCode())
}

func TestCreatePipelineVersion_InternalServerError_DBClosed(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	db.Close()
	// Try to create a new version but db is closed.
	_, err := pipelineStore.CreatePipelineVersion(
		&model.PipelineVersion{
			Name:       "pipeline_version_1",
			Parameters: `[{"Name": "param1"}]`,
			PipelineId: DefaultFakePipelineId,
		},
	)
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode(),
		"Expected create pipeline version to return error")
}

func TestDeletePipelineVersion(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	// Create a pipeline.
	pipelineStore.CreatePipeline(
		&model.Pipeline{
			Name:   "pipeline_1",
			Status: model.PipelineReady,
		})

	// Create a version under the above pipeline.
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil)
	pipelineStore.CreatePipelineVersion(
		&model.PipelineVersion{
			Name:       "pipeline_version_1",
			Parameters: `[{"Name": "param1"}]`,
			PipelineId: DefaultFakePipelineId,
			Status:     model.PipelineVersionReady,
		},
	)

	// Create a second version, which will become the default version.
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdThree, nil)
	pipelineStore.CreatePipelineVersion(
		&model.PipelineVersion{
			Name:       "pipeline_version_2",
			Parameters: `[{"Name": "param1"}]`,
			PipelineId: DefaultFakePipelineId,
			Status:     model.PipelineVersionReady,
		},
	)

	// Delete version with id being DefaultFakePipelineIdThree.
	err := pipelineStore.DeletePipelineVersion(DefaultFakePipelineIdThree)
	assert.Nil(t, err)

	// Check version removed.
	_, err = pipelineStore.GetPipelineVersion(DefaultFakePipelineIdThree)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())
}

func TestDeletePipelineVersionError(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	// Create a pipeline.
	pipelineStore.CreatePipeline(
		&model.Pipeline{
			Name:   "pipeline_1",
			Status: model.PipelineReady,
		})

	// Create a version under the above pipeline.
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil)
	pipelineStore.CreatePipelineVersion(
		&model.PipelineVersion{
			Name:       "pipeline_version_1",
			Parameters: `[{"Name": "param1"}]`,
			PipelineId: DefaultFakePipelineId,
			Status:     model.PipelineVersionReady,
		},
	)

	db.Close()
	// On closed db, create pipeline version ends in internal error.
	err := pipelineStore.DeletePipelineVersion(DefaultFakePipelineIdTwo)
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode())
}

func TestGetPipelineVersion(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	// Create a pipeline.
	pipelineStore.CreatePipeline(
		&model.Pipeline{
			Name:   "pipeline_1",
			Status: model.PipelineReady,
		})

	// Create a version under the above pipeline.
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil)
	pipelineStore.CreatePipelineVersion(
		&model.PipelineVersion{
			Name:       "pipeline_version_1",
			Parameters: `[{"Name": "param1"}]`,
			PipelineId: DefaultFakePipelineId,
			Status:     model.PipelineVersionReady,
		},
	)

	// Get pipeline version.
	pipelineVersion, err := pipelineStore.GetPipelineVersion(DefaultFakePipelineIdTwo)
	assert.Nil(t, err)
	assert.Equal(
		t,
		model.PipelineVersion{
			UUID:           DefaultFakePipelineIdTwo,
			Name:           "pipeline_version_1",
			CreatedAtInSec: 2,
			Parameters:     `[{"Name": "param1"}]`,
			PipelineId:     DefaultFakePipelineId,
			Status:         model.PipelineVersionReady,
		},
		*pipelineVersion, "Got unexpected pipeline version")
}

func TestGetDefaultPipelineVersion(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	// Create a pipeline.
	pipelineStore.CreatePipeline(
		&model.Pipeline{
			Name:   "pipeline_1",
			Status: model.PipelineReady,
		},
	)

	// Create a version under the above pipeline.
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil)
	pipelineStore.CreatePipelineVersion(
		&model.PipelineVersion{
			Name:       "pipeline_version_1",
			Parameters: `[{"Name": "param1"}]`,
			PipelineId: DefaultFakePipelineId,
			Status:     model.PipelineVersionReady,
		},
	)
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdThree, nil)
	pipelineStore.CreatePipelineVersion(
		&model.PipelineVersion{
			Name:       "pipeline_version_2",
			Parameters: `[{"Name": "param1"}]`,
			PipelineId: DefaultFakePipelineId,
			Status:     model.PipelineVersionReady,
		},
	)

	// Get pipeline version 1.
	pipelineVersion, err := pipelineStore.GetPipelineVersion(DefaultFakePipelineIdTwo)
	assert.Nil(t, err)
	assert.Equal(
		t,
		model.PipelineVersion{
			UUID:           DefaultFakePipelineIdTwo,
			Name:           "pipeline_version_1",
			CreatedAtInSec: 2,
			Parameters:     `[{"Name": "param1"}]`,
			PipelineId:     DefaultFakePipelineId,
			Status:         model.PipelineVersionReady,
		},
		*pipelineVersion, "Got unexpected pipeline version",
	)

	// Get pipeline version 2.
	pipelineVersion, err = pipelineStore.GetPipelineVersion(DefaultFakePipelineIdThree)
	assert.Nil(t, err)
	assert.Equal(
		t,
		model.PipelineVersion{
			UUID:           DefaultFakePipelineIdThree,
			Name:           "pipeline_version_2",
			CreatedAtInSec: 3,
			Parameters:     `[{"Name": "param1"}]`,
			PipelineId:     DefaultFakePipelineId,
			Status:         model.PipelineVersionReady,
		},
		*pipelineVersion, "Got unexpected pipeline version")

	// Get the latest pipeline version.
	pipelineVersion, err = pipelineStore.GetDefaultPipelineVersion(DefaultFakePipelineId)
	assert.Nil(t, err)
	assert.Equal(
		t,
		model.PipelineVersion{
			UUID:           DefaultFakePipelineIdThree,
			Name:           "pipeline_version_2",
			CreatedAtInSec: 3,
			Parameters:     `[{"Name": "param1"}]`,
			PipelineId:     DefaultFakePipelineId,
			Status:         model.PipelineVersionReady,
		},
		*pipelineVersion, "Got unexpected pipeline version")
}

// Versions uploaded within the same second tie on CreatedAtInSec.
func TestGetDefaultPipelineVersion_SameCreationSecond(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	pipelineStore.CreatePipeline(
		&model.Pipeline{
			Name:   "pipeline_1",
			Status: model.PipelineReady,
		},
	)

	// Ascending UUID order, so insertion order and UUID order disagree: without the tiebreaker
	// this returns the first-inserted version and the assertion below fails.
	for _, versionID := range []string{
		DefaultFakePipelineIdTwo,
		DefaultFakePipelineIdThree,
		DefaultFakePipelineIdFour,
	} {
		pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(versionID, nil)
		_, err := pipelineStore.CreatePipelineVersion(
			&model.PipelineVersion{
				Name:       "version_" + versionID,
				PipelineId: DefaultFakePipelineId,
				Status:     model.PipelineVersionReady,
			},
		)
		require.Nil(t, err)
	}

	// Force the tie that the fake clock's per-call increment otherwise hides.
	_, err := db.Exec(
		"UPDATE pipeline_versions SET CreatedAtInSec = ? WHERE PipelineId = ?",
		100, DefaultFakePipelineId,
	)
	require.Nil(t, err)

	for i := 0; i < 5; i++ {
		pipelineVersion, err := pipelineStore.GetDefaultPipelineVersion(DefaultFakePipelineId)
		require.Nil(t, err)
		require.Equal(
			t,
			DefaultFakePipelineIdFour,
			pipelineVersion.UUID,
			"a tie on CreatedAtInSec must resolve to the highest UUID on every call",
		)
	}
}

func TestGetPipelineVersion_InternalError(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	db.Close()
	// Internal error because of closed DB.
	_, err := pipelineStore.GetPipelineVersion("123")
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode(),
		"Expected get pipeline to return internal error")
}

func TestGetPipelineVersion_NotFound_VersionStatusCreating(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	// Create a pipeline.
	pipelineStore.CreatePipeline(
		&model.Pipeline{
			Name:   "pipeline_1",
			Status: model.PipelineReady,
		})

	// Create a version under the above pipeline.
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil)
	pipelineStore.CreatePipelineVersion(
		&model.PipelineVersion{
			Name:       "pipeline_version_1",
			Parameters: `[{"Name": "param1"}]`,
			PipelineId: DefaultFakePipelineId,
			Status:     model.PipelineVersionCreating,
		},
	)

	_, err := pipelineStore.GetPipelineVersion(DefaultFakePipelineIdTwo)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode(),
		"Expected get pipeline to return not found")
}

func TestGetPipelineVersion_NotFoundError(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	_, err := pipelineStore.GetPipelineVersion(DefaultFakePipelineId)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode(),
		"Expected get pipeline to return not found")
}

func TestListPipelineVersion_FilterOutNotReady(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	// Create a pipeline.
	pipelineStore.CreatePipeline(
		&model.Pipeline{
			Name:   "pipeline_1",
			Status: model.PipelineReady,
		})

	// Create a first version with status ready.
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil)
	pipelineStore.CreatePipelineVersion(
		&model.PipelineVersion{
			Name:       "pipeline_version_1",
			Parameters: `[{"Name": "param1"}]`,
			PipelineId: DefaultFakePipelineId,
			Status:     model.PipelineVersionReady,
		},
	)

	// Create a second version with status ready.
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdThree, nil)
	pipelineStore.CreatePipelineVersion(
		&model.PipelineVersion{
			Name:       "pipeline_version_2",
			Parameters: `[{"Name": "param1"}]`,
			PipelineId: DefaultFakePipelineId,
			Status:     model.PipelineVersionReady,
		},
	)

	// Create a third version with status creating.
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdFour, nil)
	pipelineStore.CreatePipelineVersion(
		&model.PipelineVersion{
			Name:       "pipeline_version_3",
			Parameters: `[{"Name": "param1"}]`,
			PipelineId: DefaultFakePipelineId,
			Status:     model.PipelineVersionCreating,
		},
	)

	pipelineVersionsExpected := []*model.PipelineVersion{
		{
			UUID:           DefaultFakePipelineIdTwo,
			CreatedAtInSec: 2,
			Name:           "pipeline_version_1",
			Parameters:     `[{"Name": "param1"}]`,
			PipelineId:     DefaultFakePipelineId,
			Status:         model.PipelineVersionReady,
		},
		{
			UUID:           DefaultFakePipelineIdThree,
			CreatedAtInSec: 3,
			Name:           "pipeline_version_2",
			Parameters:     `[{"Name": "param1"}]`,
			PipelineId:     DefaultFakePipelineId,
			Status:         model.PipelineVersionReady,
		},
	}

	opts, err := list.NewOptions(&model.PipelineVersion{}, 10, "id", nil)
	assert.Nil(t, err)

	pipelineVersions, totalSize, nextPageToken, err := pipelineStore.ListPipelineVersions(DefaultFakePipelineId, opts, nil)

	assert.Nil(t, err)
	assert.Equal(t, "", nextPageToken)
	assert.Equal(t, 2, totalSize)
	assert.Equal(t, pipelineVersionsExpected, pipelineVersions)
}

func TestListPipelineVersions_Pagination(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	// Create a pipeline.
	pipelineStore.CreatePipeline(
		&model.Pipeline{
			Name:   "pipeline_1",
			Status: model.PipelineReady,
		})

	// Create "version_1" with DefaultFakePipelineIdTwo.
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil)
	pipelineStore.CreatePipelineVersion(
		&model.PipelineVersion{
			Name:       "pipeline_version_1",
			Parameters: `[{"Name": "param1"}]`,
			PipelineId: DefaultFakePipelineId,
			Status:     model.PipelineVersionReady,
		},
	)

	// Create "version_3" with DefaultFakePipelineIdThree.
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdThree, nil)
	pipelineStore.CreatePipelineVersion(
		&model.PipelineVersion{
			Name:       "pipeline_version_3",
			Parameters: `[{"Name": "param1"}]`,
			PipelineId: DefaultFakePipelineId,
			Status:     model.PipelineVersionReady,
		},
	)

	// Create "version_2" with DefaultFakePipelineIdFour.
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdFour, nil)
	pipelineStore.CreatePipelineVersion(
		&model.PipelineVersion{
			Name:       "pipeline_version_2",
			Parameters: `[{"Name": "param1"}]`,
			PipelineId: DefaultFakePipelineId,
			Status:     model.PipelineVersionReady,
		},
	)

	// Create "version_4" with DefaultFakePipelineIdFive.
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdFive, nil)
	pipelineStore.CreatePipelineVersion(
		&model.PipelineVersion{
			Name:       "pipeline_version_4",
			Parameters: `[{"Name": "param1"}]`,
			PipelineId: DefaultFakePipelineId,
			Status:     model.PipelineVersionReady,
		},
	)

	// List results in 2 pages: first page containing version_1 and version_2;
	// and second page containing verion_3 and version_4.
	opts, err := list.NewOptions(&model.PipelineVersion{}, 2, "name", nil)
	assert.Nil(t, err)
	pipelineVersions, totalSize, nextPageToken, err := pipelineStore.ListPipelineVersions(DefaultFakePipelineId, opts, nil)
	assert.Nil(t, err)
	assert.NotEmpty(t, nextPageToken)
	assert.Equal(t, 4, totalSize)

	// First page.
	assert.Equal(t, pipelineVersions, []*model.PipelineVersion{
		{
			UUID:           DefaultFakePipelineIdTwo,
			CreatedAtInSec: 2,
			Name:           "pipeline_version_1",
			Parameters:     `[{"Name": "param1"}]`,
			PipelineId:     DefaultFakePipelineId,
			Status:         model.PipelineVersionReady,
		},
		{
			UUID:           DefaultFakePipelineIdFour,
			CreatedAtInSec: 4,
			Name:           "pipeline_version_2",
			Parameters:     `[{"Name": "param1"}]`,
			PipelineId:     DefaultFakePipelineId,
			Status:         model.PipelineVersionReady,
		},
	})

	opts, err = list.NewOptionsFromToken(nextPageToken, 2)
	assert.Nil(t, err)
	pipelineVersions, totalSize, nextPageToken, err = pipelineStore.ListPipelineVersions(DefaultFakePipelineId, opts, nil)
	assert.Nil(t, err)

	// Second page.
	assert.Empty(t, nextPageToken)
	assert.Equal(t, 4, totalSize)
	assert.Equal(t, pipelineVersions, []*model.PipelineVersion{
		{
			UUID:           DefaultFakePipelineIdThree,
			CreatedAtInSec: 3,
			Name:           "pipeline_version_3",
			Parameters:     `[{"Name": "param1"}]`,
			PipelineId:     DefaultFakePipelineId,
			Status:         model.PipelineVersionReady,
		},
		{
			UUID:           DefaultFakePipelineIdFive,
			CreatedAtInSec: 5,
			Name:           "pipeline_version_4",
			Parameters:     `[{"Name": "param1"}]`,
			PipelineId:     DefaultFakePipelineId,
			Status:         model.PipelineVersionReady,
		},
	})
}

func TestListPipelineVersions_Pagination_Descend(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	// Create a pipeline.
	pipelineStore.CreatePipeline(
		&model.Pipeline{
			Name:   "pipeline_1",
			Status: model.PipelineReady,
		})

	// Create "version_1" with DefaultFakePipelineIdTwo.
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil)
	pipelineStore.CreatePipelineVersion(
		&model.PipelineVersion{
			Name:        "pipeline_version_1",
			Parameters:  `[{"Name": "param1"}]`,
			PipelineId:  DefaultFakePipelineId,
			Status:      model.PipelineVersionReady,
			Description: "version_1",
		},
	)

	// Create "version_3" with DefaultFakePipelineIdThree.
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdThree, nil)
	pipelineStore.CreatePipelineVersion(
		&model.PipelineVersion{
			Name:       "pipeline_version_3",
			Parameters: `[{"Name": "param1"}]`,
			PipelineId: DefaultFakePipelineId,
			Status:     model.PipelineVersionReady,
		},
	)

	// Create "version_2" with DefaultFakePipelineIdFour.
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdFour, nil)
	pipelineStore.CreatePipelineVersion(
		&model.PipelineVersion{
			Name:       "pipeline_version_2",
			Parameters: `[{"Name": "param1"}]`,
			PipelineId: DefaultFakePipelineId,
			Status:     model.PipelineVersionReady,
		},
	)

	// Create "version_4" with DefaultFakePipelineIdFive.
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdFive, nil)
	pipelineStore.CreatePipelineVersion(
		&model.PipelineVersion{
			Name:       "pipeline_version_4",
			Parameters: `[{"Name": "param1"}]`,
			PipelineId: DefaultFakePipelineId,
			Status:     model.PipelineVersionReady,
		},
	)

	// List result in 2 pages: first page "version_4" and "version_3"; second
	// page "version_2" and "version_1".
	opts, err := list.NewOptions(&model.PipelineVersion{}, 2, "name desc", nil)
	assert.Nil(t, err)
	pipelineVersions, totalSize, nextPageToken, err := pipelineStore.ListPipelineVersions(DefaultFakePipelineId, opts, nil)
	assert.Nil(t, err)
	assert.NotEmpty(t, nextPageToken)
	assert.Equal(t, 4, totalSize)

	// First page.
	assert.Equal(t, pipelineVersions, []*model.PipelineVersion{
		{
			UUID:           DefaultFakePipelineIdFive,
			CreatedAtInSec: 5,
			Name:           "pipeline_version_4",
			Parameters:     `[{"Name": "param1"}]`,
			PipelineId:     DefaultFakePipelineId,
			Status:         model.PipelineVersionReady,
		},
		{
			UUID:           DefaultFakePipelineIdThree,
			CreatedAtInSec: 3,
			Name:           "pipeline_version_3",
			Parameters:     `[{"Name": "param1"}]`,
			PipelineId:     DefaultFakePipelineId,
			Status:         model.PipelineVersionReady,
		},
	})

	opts, err = list.NewOptionsFromToken(nextPageToken, 2)
	assert.Nil(t, err)
	pipelineVersions, totalSize, nextPageToken, err = pipelineStore.ListPipelineVersions(DefaultFakePipelineId, opts, nil)
	assert.Nil(t, err)
	assert.Empty(t, nextPageToken)
	assert.Equal(t, 4, totalSize)

	// Second Page.
	assert.Equal(
		t, pipelineVersions, []*model.PipelineVersion{
			{
				UUID:           DefaultFakePipelineIdFour,
				CreatedAtInSec: 4,
				Name:           "pipeline_version_2",
				Parameters:     `[{"Name": "param1"}]`,
				PipelineId:     DefaultFakePipelineId,
				Status:         model.PipelineVersionReady,
			},
			{
				UUID:           DefaultFakePipelineIdTwo,
				CreatedAtInSec: 2,
				Name:           "pipeline_version_1",
				Description:    "version_1",
				Parameters:     `[{"Name": "param1"}]`,
				PipelineId:     DefaultFakePipelineId,
				Status:         model.PipelineVersionReady,
			},
		},
	)
}

func TestListPipelineVersions_Pagination_LessThanPageSize(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	// Create a pipeline.
	pipelineStore.CreatePipeline(
		&model.Pipeline{
			Name:   "pipeline_1",
			Status: model.PipelineReady,
		})

	// Create a version under the above pipeline.
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil)
	pipelineStore.CreatePipelineVersion(
		&model.PipelineVersion{
			Name:       "pipeline_version_1",
			Parameters: `[{"Name": "param1"}]`,
			PipelineId: DefaultFakePipelineId,
			Status:     model.PipelineVersionReady,
		},
	)

	opts, err := list.NewOptions(&model.PipelineVersion{}, 2, "", nil)
	assert.Nil(t, err)
	pipelineVersions, totalSize, nextPageToken, err := pipelineStore.ListPipelineVersions(DefaultFakePipelineId, opts, nil)
	assert.Nil(t, err)
	assert.Equal(t, "", nextPageToken)
	assert.Equal(t, 1, totalSize)
	assert.Equal(t, pipelineVersions, []*model.PipelineVersion{
		{
			UUID:           DefaultFakePipelineIdTwo,
			Name:           "pipeline_version_1",
			CreatedAtInSec: 2,
			Parameters:     `[{"Name": "param1"}]`,
			PipelineId:     DefaultFakePipelineId,
			Status:         model.PipelineVersionReady,
		},
	})
}

func TestListPipelineVersions_WithFilter(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	// Create a pipeline.
	pipelineStore.CreatePipeline(
		&model.Pipeline{
			Name:   "pipeline_1",
			Status: model.PipelineReady,
		})

	// Create "version_1" with DefaultFakePipelineIdTwo.
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil)
	pipelineStore.CreatePipelineVersion(
		&model.PipelineVersion{
			Name:       "pipeline_version_1",
			Parameters: `[{"Name": "param1"}]`,
			PipelineId: DefaultFakePipelineId,
			Status:     model.PipelineVersionReady,
		},
	)

	// Create "version_2" with DefaultFakePipelineIdThree.
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdThree, nil)
	pipelineStore.CreatePipelineVersion(
		&model.PipelineVersion{
			Name:       "pipeline_version_2",
			Parameters: `[{"Name": "param1"}]`,
			PipelineId: DefaultFakePipelineId,
			Status:     model.PipelineVersionReady,
		},
	)

	// Filter for name being equal to pipeline_version_1
	equalFilterProto := &api.Filter{
		Predicates: []*api.Predicate{
			{
				Key:       "name",
				Operation: api.Predicate_EQUALS,
				Value:     &api.Predicate_StringValue{StringValue: "pipeline_version_1"},
			},
		},
	}
	equalFilter, _ := filter.New(equalFilterProto)

	// Filter for name prefix being pipeline_version
	prefixFilterProto := &api.Filter{
		Predicates: []*api.Predicate{
			{
				Key:       "name",
				Operation: api.Predicate_IS_SUBSTRING,
				Value:     &api.Predicate_StringValue{StringValue: "pipeline_version"},
			},
		},
	}
	prefixFilter, _ := filter.New(prefixFilterProto)

	// Only return 1 pipeline version with equal filter.
	opts, err := list.NewOptions(&model.PipelineVersion{}, 10, "id", equalFilter)
	assert.Nil(t, err)
	_, totalSize, nextPageToken, err := pipelineStore.ListPipelineVersions(DefaultFakePipelineId, opts, nil)
	assert.Nil(t, err)
	assert.Equal(t, "", nextPageToken)
	assert.Equal(t, 1, totalSize)

	// Return 2 pipeline versions without filter.
	opts, err = list.NewOptions(&model.PipelineVersion{}, 10, "id", nil)
	assert.Nil(t, err)
	_, totalSize, nextPageToken, err = pipelineStore.ListPipelineVersions(DefaultFakePipelineId, opts, nil)
	assert.Nil(t, err)
	assert.Equal(t, "", nextPageToken)
	assert.Equal(t, 2, totalSize)

	// Return 2 pipeline versions with prefix filter.
	opts, err = list.NewOptions(&model.PipelineVersion{}, 10, "id", prefixFilter)
	assert.Nil(t, err)
	_, totalSize, nextPageToken, err = pipelineStore.ListPipelineVersions(DefaultFakePipelineId, opts, nil)
	assert.Nil(t, err)
	assert.Equal(t, "", nextPageToken)
	assert.Equal(t, 2, totalSize)
}

func TestListPipelineVersionsError(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	db.Close()
	// Internal error because of closed DB.
	opts, err := list.NewOptions(&model.PipelineVersion{}, 2, "", nil)
	assert.Nil(t, err)
	_, _, _, err = pipelineStore.ListPipelineVersions(DefaultFakePipelineId, opts, nil)
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode())
}

func TestUpdatePipelineVersionStatus(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	// Create a pipeline.
	pipelineStore.CreatePipeline(
		&model.Pipeline{
			Name:   "pipeline_1",
			Status: model.PipelineReady,
		})

	// Create a version under the above pipeline.
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil)
	pipelineVersion, _ := pipelineStore.CreatePipelineVersion(
		&model.PipelineVersion{
			Name:       "pipeline_version_1",
			Parameters: `[{"Name": "param1"}]`,
			PipelineId: DefaultFakePipelineId,
			Status:     model.PipelineVersionReady,
		},
	)

	// Change version to deleting status
	err := pipelineStore.UpdatePipelineVersionStatus(
		pipelineVersion.UUID, model.PipelineVersionDeleting)
	assert.Nil(t, err)

	// Check the new status by retrieving this pipeline version.
	retrievedPipelineVersion, err := pipelineStore.GetPipelineVersionWithStatus(
		pipelineVersion.UUID, model.PipelineVersionDeleting)
	assert.Nil(t, err)
	assert.Equal(t, *retrievedPipelineVersion, model.PipelineVersion{
		UUID:           DefaultFakePipelineIdTwo,
		Name:           "pipeline_version_1",
		CreatedAtInSec: 2,
		Parameters:     `[{"Name": "param1"}]`,
		PipelineId:     DefaultFakePipelineId,
		Status:         model.PipelineVersionDeleting,
	})
}

func TestUpdatePipelineVersionStatusError(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	db.Close()
	// Internal error because of closed DB.
	err := pipelineStore.UpdatePipelineVersionStatus(
		DefaultFakePipelineId, model.PipelineVersionDeleting)
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode())
}

var v2SpecHelloWorld = `components:
comp-hello-world:
  executorLabel: exec-hello-world
  inputDefinitions:
	parameters:
	  param1:
		parameterType: STRING
deploymentSpec:
executors:
  exec-hello-world:
	container:
	  args:
	  - "--param1"
	  - "{{$.inputs.parameters['param1']}}"
	  command:
	  - sh
	  - "-ec"
	  - |
		program_path=$(mktemp)
		printf "%s" "$0" > "$program_path"
		python3 -u "$program_path" "$@"
	  - |
		def hello_world(param1):
			print(param1)
			return param1

		import argparse
		_parser = argparse.ArgumentParser(prog='Hello world', description='')
		_parser.add_argument("--param1", dest="param1", type=str, required=True, default=argparse.SUPPRESS)
		_parsed_args = vars(_parser.parse_args())

		_outputs = hello_world(**_parsed_args)
	  image: python:3.11
pipelineInfo:
name: hello-world
root:
dag:
  tasks:
	hello-world:
	  cachingOptions:
		enableCache: true
	  componentRef:
		name: comp-hello-world
	  inputs:
		parameters:
		  param1:
			componentInputParameter: param1
	  taskInfo:
		name: hello-world
inputDefinitions:
  parameters:
	param1:
	  parameterType: STRING
schemaVersion: 2.1.0
sdkVersion: kfp-1.6.5
`
var v1SpecHelloWorld = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  generateName: hello-world-
spec:
  entrypoint: whalesay
  templates:
  - name: whalesay
    inputs:
      parameters:
      - name: dup
        value: "value1"
    container:
      image: docker/whalesay:latest`

func TestUpdatePipelineFields_DisplayNameOnly(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	p := createPipeline("test-pipeline", "desc", "")
	created, err := pipelineStore.CreatePipeline(p)
	assert.Nil(t, err)

	// Update only display name, tags should remain nil (unchanged)
	err = pipelineStore.UpdatePipelineFields(created.UUID, PipelineUpdate{DisplayName: "new-display-name"})
	assert.Nil(t, err)

	retrieved, err := pipelineStore.GetPipeline(created.UUID)
	assert.Nil(t, err)
	assert.Equal(t, "new-display-name", retrieved.DisplayName)
}

func TestUpdatePipelineFields_AddTags(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	p := createPipeline("test-pipeline", "desc", "")
	created, err := pipelineStore.CreatePipeline(p)
	assert.Nil(t, err)

	tags := map[string]string{"env": "prod", "team": "ml"}
	err = pipelineStore.UpdatePipelineFields(created.UUID, PipelineUpdate{Tags: tags})
	assert.Nil(t, err)

	loadedTags, err := pipelineStore.GetPipelineTags(created.UUID)
	assert.Nil(t, err)
	assert.Equal(t, tags, loadedTags)
}

func TestUpdatePipelineFields_ReplaceTags(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	p := createPipeline("test-pipeline", "desc", "")
	created, err := pipelineStore.CreatePipeline(p)
	assert.Nil(t, err)

	// Set initial tags
	err = pipelineStore.UpdatePipelineFields(created.UUID, PipelineUpdate{Tags: map[string]string{"env": "dev"}})
	assert.Nil(t, err)

	// Replace with new tags
	newTags := map[string]string{"team": "ml-ops"}
	err = pipelineStore.UpdatePipelineFields(created.UUID, PipelineUpdate{Tags: newTags})
	assert.Nil(t, err)

	loadedTags, err := pipelineStore.GetPipelineTags(created.UUID)
	assert.Nil(t, err)
	assert.Equal(t, newTags, loadedTags)
}

func TestUpdatePipelineFields_ClearTags(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	p := createPipeline("test-pipeline", "desc", "")
	created, err := pipelineStore.CreatePipeline(p)
	assert.Nil(t, err)

	// Set tags first
	err = pipelineStore.UpdatePipelineFields(created.UUID, PipelineUpdate{Tags: map[string]string{"env": "prod"}})
	assert.Nil(t, err)

	// Clear with empty map
	err = pipelineStore.UpdatePipelineFields(created.UUID, PipelineUpdate{Tags: map[string]string{}})
	assert.Nil(t, err)

	loadedTags, err := pipelineStore.GetPipelineTags(created.UUID)
	assert.Nil(t, err)
	assert.Nil(t, loadedTags, "Tags should be nil after clearing")
}

func TestUpdatePipelineFields_NilTagsPreservesExisting(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	p := createPipeline("test-pipeline", "desc", "")
	created, err := pipelineStore.CreatePipeline(p)
	assert.Nil(t, err)

	// Set tags
	originalTags := map[string]string{"env": "prod"}
	err = pipelineStore.UpdatePipelineFields(created.UUID, PipelineUpdate{Tags: originalTags})
	assert.Nil(t, err)

	// Update with nil tags should preserve existing tags
	err = pipelineStore.UpdatePipelineFields(created.UUID, PipelineUpdate{DisplayName: "updated-name"})
	assert.Nil(t, err)

	loadedTags, err := pipelineStore.GetPipelineTags(created.UUID)
	assert.Nil(t, err)
	assert.Equal(t, originalTags, loadedTags)

	retrieved, err := pipelineStore.GetPipeline(created.UUID)
	assert.Nil(t, err)
	assert.Equal(t, "updated-name", retrieved.DisplayName)
}

func TestUpdatePipelineFields_DisplayNameAndTags(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	p := createPipeline("test-pipeline", "desc", "")
	created, err := pipelineStore.CreatePipeline(p)
	assert.Nil(t, err)

	tags := map[string]string{"env": "staging"}
	err = pipelineStore.UpdatePipelineFields(created.UUID, PipelineUpdate{DisplayName: "new-name", Tags: tags})
	assert.Nil(t, err)

	retrieved, err := pipelineStore.GetPipeline(created.UUID)
	assert.Nil(t, err)
	assert.Equal(t, "new-name", retrieved.DisplayName)

	loadedTags, err := pipelineStore.GetPipelineTags(created.UUID)
	assert.Nil(t, err)
	assert.Equal(t, tags, loadedTags)
}

func TestGetPipelineVersionByName_SameNameDifferentPipelines(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil),
		testDialect)

	pipelineA, err := pipelineStore.CreatePipeline(createPipeline("pipeline-a", "", ""))
	assert.Nil(t, err)

	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil)
	pipelineB, err := pipelineStore.CreatePipeline(createPipeline("pipeline-b", "", ""))
	assert.Nil(t, err)

	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdThree, nil)
	_, err = pipelineStore.CreatePipelineVersion(
		createPipelineVersion(pipelineA.UUID, "v1.0", "", "", "", ""))
	assert.Nil(t, err)

	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdFour, nil)
	_, err = pipelineStore.CreatePipelineVersion(
		createPipelineVersion(pipelineB.UUID, "v1.0", "", "", "", ""))
	assert.Nil(t, err)

	versionA, err := pipelineStore.GetPipelineVersionByName(pipelineA.UUID, "v1.0")
	assert.Nil(t, err)
	assert.Equal(t, "v1.0", versionA.Name)
	assert.Equal(t, pipelineA.UUID, versionA.PipelineId)

	versionB, err := pipelineStore.GetPipelineVersionByName(pipelineB.UUID, "v1.0")
	assert.Nil(t, err)
	assert.Equal(t, "v1.0", versionB.Name)
	assert.Equal(t, pipelineB.UUID, versionB.PipelineId)
}

// TestGetPipelineVersionByName_CaseInsensitive guards the read-path half of
// the fix from https://github.com/kubeflow/pipelines/pull/12379#discussion_r3936849356:
// once creation enforces LOWER(Name) uniqueness within a pipeline, exact-
// name lookups must use the same case-insensitive equivalence, otherwise a
// lookup for "foo" would not find a version stored as "Foo".
func TestGetPipelineVersionByName_CaseInsensitive(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil),
		testDialect)

	pipeline, err := pipelineStore.CreatePipeline(createPipelineV1("pipeline1"))
	assert.Nil(t, err)

	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil)
	resVersion, err := pipelineStore.CreatePipelineVersion(
		createPipelineVersion(pipeline.UUID, "Foo", "", "", "", ""))
	assert.Nil(t, err)

	version, err := pipelineStore.GetPipelineVersionByName(pipeline.UUID, "foo")
	assert.Nil(t, err)
	assert.Equal(t, resVersion.UUID, version.UUID)
	assert.Equal(t, "Foo", version.Name)
}

func TestGetPipelineVersionByName_SQL_NotFound(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil),
		testDialect)

	_, err := pipelineStore.CreatePipeline(createPipeline("pipeline-a", "", ""))
	assert.Nil(t, err)

	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil)
	_, err = pipelineStore.CreatePipelineVersion(
		createPipelineVersion(DefaultFakePipelineId, "v1.0", "", "", "", ""))
	assert.Nil(t, err)

	_, err = pipelineStore.GetPipelineVersionByName(DefaultFakePipelineId, "nonexistent")
	assert.NotNil(t, err)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())
}

func TestGetPipelineVersionByName_WrongPipeline(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil),
		testDialect)

	_, err := pipelineStore.CreatePipeline(createPipeline("pipeline-a", "", ""))
	assert.Nil(t, err)

	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil)
	_, err = pipelineStore.CreatePipelineVersion(
		createPipelineVersion(DefaultFakePipelineId, "v1.0", "", "", "", ""))
	assert.Nil(t, err)

	_, err = pipelineStore.GetPipelineVersionByName("nonexistent-pipeline-id", "v1.0")
	assert.NotNil(t, err)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())
}

func TestListPipelines_WithTagFilter(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	// Create pipeline_foo with tag env=prod
	p1 := createPipeline("pipeline_foo", "desc", "")
	p1.Tags = map[string]string{"env": "prod"}
	created1, err := pipelineStore.CreatePipeline(p1)
	assert.Nil(t, err)

	// Create pipeline_bar with tag env=dev
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil)
	p2 := createPipeline("pipeline_bar", "desc", "")
	p2.Tags = map[string]string{"env": "dev"}
	_, err = pipelineStore.CreatePipeline(p2)
	assert.Nil(t, err)

	opts, err := list.NewOptions(&model.Pipeline{}, 10, "id", nil)
	assert.Nil(t, err)

	// Filter by env=prod — should return only pipeline_foo
	pipelines, totalSize, _, err := pipelineStore.ListPipelines(&model.FilterContext{}, opts, &model.PipelineListOptions{TagFilters: map[string]string{"env": "prod"}})
	assert.Nil(t, err)
	assert.Equal(t, 1, totalSize)
	assert.Equal(t, 1, len(pipelines))
	assert.Equal(t, created1.UUID, pipelines[0].UUID)
	assert.Equal(t, "pipeline_foo", pipelines[0].Name)

	// Filter by env=staging — should return nothing
	pipelines, totalSize, _, err = pipelineStore.ListPipelines(&model.FilterContext{}, opts, &model.PipelineListOptions{TagFilters: map[string]string{"env": "staging"}})
	assert.Nil(t, err)
	assert.Equal(t, 0, totalSize)
	assert.Equal(t, 0, len(pipelines))
}

func TestListPipelineVersions_WithTagFilter(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	// Create parent pipeline
	p := createPipeline("pipeline_1", "desc", "")
	_, err := pipelineStore.CreatePipeline(p)
	assert.Nil(t, err)

	// Create version_1 with tag stage=prod
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil)
	pv1 := &model.PipelineVersion{
		Name:       "version_1",
		PipelineId: DefaultFakePipelineId,
		Status:     model.PipelineVersionReady,
		Tags:       map[string]string{"stage": "prod"},
	}
	created1, err := pipelineStore.CreatePipelineVersion(pv1)
	assert.Nil(t, err)

	// Create version_2 with tag stage=dev
	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdThree, nil)
	pv2 := &model.PipelineVersion{
		Name:       "version_2",
		PipelineId: DefaultFakePipelineId,
		Status:     model.PipelineVersionReady,
		Tags:       map[string]string{"stage": "dev"},
	}
	_, err = pipelineStore.CreatePipelineVersion(pv2)
	assert.Nil(t, err)

	opts, err := list.NewOptions(&model.PipelineVersion{}, 10, "id", nil)
	assert.Nil(t, err)

	// Filter by stage=prod — should return only version_1
	versions, totalSize, _, err := pipelineStore.ListPipelineVersions(DefaultFakePipelineId, opts, map[string]string{"stage": "prod"})
	assert.Nil(t, err)
	assert.Equal(t, 1, totalSize)
	assert.Equal(t, 1, len(versions))
	assert.Equal(t, created1.UUID, versions[0].UUID)
	assert.Equal(t, "version_1", versions[0].Name)

	// Filter by stage=staging — should return nothing
	versions, totalSize, _, err = pipelineStore.ListPipelineVersions(DefaultFakePipelineId, opts, map[string]string{"stage": "staging"})
	assert.Nil(t, err)
	assert.Equal(t, 0, totalSize)
	assert.Equal(t, 0, len(versions))
}

func TestGetAnyPipelineVersionID(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil),
		testDialect)

	pipeline, err := pipelineStore.CreatePipeline(createPipeline("pipeline", "", ""))
	require.Nil(t, err)

	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil)
	otherPipeline, err := pipelineStore.CreatePipeline(createPipeline("other-pipeline", "", ""))
	require.Nil(t, err)

	pipelineVersionID, err := pipelineStore.GetAnyPipelineVersionID(pipeline.UUID)
	require.Nil(t, err)
	assert.Empty(t, pipelineVersionID)

	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdThree, nil)
	version, err := pipelineStore.CreatePipelineVersion(
		createPipelineVersion(pipeline.UUID, "v1.0", "", "", "", ""))
	require.Nil(t, err)

	pipelineVersionID, err = pipelineStore.GetAnyPipelineVersionID(pipeline.UUID)
	require.Nil(t, err)
	assert.Equal(t, version.UUID, pipelineVersionID)

	// Another pipeline's version must not answer for this one.
	pipelineVersionID, err = pipelineStore.GetAnyPipelineVersionID(otherPipeline.UUID)
	require.Nil(t, err)
	assert.Empty(t, pipelineVersionID)
}

func TestGetAnyPipelineVersionID_IgnoresDeletedVersions(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil),
		testDialect)

	pipeline, err := pipelineStore.CreatePipeline(createPipeline("pipeline", "", ""))
	require.Nil(t, err)

	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil)
	version, err := pipelineStore.CreatePipelineVersion(
		createPipelineVersion(pipeline.UUID, "v1.0", "", "", "", ""))
	require.Nil(t, err)

	require.Nil(t, pipelineStore.UpdatePipelineVersionStatus(version.UUID, model.PipelineVersionDeleting))

	pipelineVersionID, err := pipelineStore.GetAnyPipelineVersionID(pipeline.UUID)
	require.Nil(t, err)
	assert.Empty(t, pipelineVersionID)
}

func TestPipelineVersionParentGuardProductionDatabases(t *testing.T) {
	for _, driver := range []string{"mysql", "pgx"} {
		t.Run(driver, func(t *testing.T) {
			dbs, d := recurringIntegrationDatabases(t, driver)
			var version string
			require.NoError(t, dbs[0].QueryRow("SELECT VERSION()").Scan(&version))
			t.Logf("Pipeline parent lock test on %s", version)
			engine := driver
			if strings.Contains(version, "MariaDB") {
				engine = "mariadb"
			}

			writer := NewPipelineStore(dbs[1], util.NewRealTime(), util.NewUUIDGenerator(), d)
			deleter := NewPipelineStore(dbs[2], util.NewRealTime(), util.NewUUIDGenerator(), d)
			sessionQuery := "SELECT CONNECTION_ID()"
			if driver == "pgx" {
				sessionQuery = "SELECT pg_backend_pid()"
			}
			var writerID, deleterID int64
			require.NoError(t, dbs[1].QueryRow(sessionQuery).Scan(&writerID))
			require.NoError(t, dbs[2].QueryRow(sessionQuery).Scan(&deleterID))

			raceDelete := func(t *testing.T, cascade bool) {
				parent, err := writer.CreatePipeline(createPipeline(t.Name(), "", ""))
				require.NoError(t, err)
				remove := deleter.DeletePipelineIfEmpty
				var existing *model.PipelineVersion
				if cascade {
					remove = deleter.DeletePipelineAndVersions
					existing, err = writer.CreatePipelineVersionReady(createPipelineVersion(parent.UUID, "existing", "", "", "", ""))
					require.NoError(t, err)
				}

				tx, err := dbs[0].Begin()
				require.NoError(t, err)
				defer tx.Rollback()
				lockRow := func(table, id string) {
					t.Helper()
					q := d.QuoteIdentifier
					query, args, err := d.QueryBuilder().Select(q("UUID")).From(q(table)).Where(sq.Eq{q("UUID"): id}).ToSql()
					require.NoError(t, err)
					var locked string
					require.NoError(t, tx.QueryRow(d.SelectForUpdate(query)+" NOWAIT", args...).Scan(&locked), table)
					require.Equal(t, id, locked)
				}

				// Hold the parent until both sessions are waiting on a database lock.
				lockRow("pipelines", parent.UUID)
				writeResult, deleteResult := make(chan error, 1), make(chan error, 1)
				go func() {
					_, err := writer.CreatePipelineVersionReady(createPipelineVersion(parent.UUID, "new", "", "", "", ""))
					writeResult <- err
				}()
				go func() { deleteResult <- remove(parent.UUID) }()
				recurringWaitForLock(t, dbs[3], engine, writerID)
				recurringWaitForLock(t, dbs[3], engine, deleterID)
				if cascade {
					// A child-first DELETE would already hold this row while waiting
					// for the parent. NOWAIT catches that inversion before release.
					lockRow("pipeline_versions", existing.UUID)
				}
				require.NoError(t, tx.Commit())

				writeErr, deleteErr := <-writeResult, <-deleteResult
				if writeErr == nil && !cascade {
					require.True(t, util.IsUserErrorCodeMatch(deleteErr, codes.InvalidArgument), "delete returned %v", deleteErr)
					saved, err := writer.GetDefaultPipelineVersion(parent.UUID)
					require.NoError(t, err)
					require.Equal(t, "new", saved.Name)
					return
				}
				require.NoError(t, deleteErr)
				if writeErr != nil {
					require.True(t, util.IsUserErrorCodeMatch(writeErr, codes.InvalidArgument), "write returned %v", writeErr)
				}
				_, err = writer.GetPipeline(parent.UUID)
				require.True(t, util.IsUserErrorCodeMatch(err, codes.NotFound), "lookup returned %v", err)
				id, err := writer.GetAnyPipelineVersionID(parent.UUID)
				require.NoError(t, err)
				require.Empty(t, id)
			}
			t.Run("non-cascade", func(t *testing.T) { raceDelete(t, false) })
			t.Run("cascade", func(t *testing.T) { raceDelete(t, true) })
		})
	}
}

func TestDeletePipelineAndVersions(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()

	// Pin to one connection so the per-connection PRAGMA sticks for all queries.
	db.SetMaxOpenConns(1)
	_, err := db.Exec("PRAGMA foreign_keys = ON")
	require.Nil(t, err)

	pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	pipeline, err := pipelineStore.CreatePipeline(createPipeline("pipeline1", "test pipeline", "ns1"))
	require.Nil(t, err)

	pipelineTags := map[string]string{"env": "prod"}
	err = pipelineStore.UpdatePipelineFields(pipeline.UUID, PipelineUpdate{Tags: pipelineTags})
	require.Nil(t, err)

	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil))
	_, err = pipelineStore.CreatePipelineVersion(createPipelineVersion(pipeline.UUID, "v1", "version 1", "", "", ""))
	require.Nil(t, err)

	versionTags := map[string]string{"stage": "stable"}
	err = pipelineStore.UpdatePipelineVersionFields(DefaultFakePipelineIdTwo, "", versionTags)
	require.Nil(t, err)

	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdThree, nil))
	_, err = pipelineStore.CreatePipelineVersion(createPipelineVersion(pipeline.UUID, "v2", "version 2", "", "", ""))
	require.Nil(t, err)

	// A version stuck in DELETING (issue #14454) must also be removed.
	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdFour, nil))
	_, err = pipelineStore.CreatePipelineVersion(createPipelineVersion(pipeline.UUID, "v3-stuck", "stuck version", "", "", ""))
	require.Nil(t, err)
	require.Nil(t, pipelineStore.UpdatePipelineVersionStatus(DefaultFakePipelineIdFour, model.PipelineVersionDeleting))

	// Second pipeline with its own version and tag — must survive the cascade.
	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdFive, nil))
	otherPipeline, err := pipelineStore.CreatePipeline(createPipeline("pipeline2", "other pipeline", "ns1"))
	require.Nil(t, err)

	otherPipelineTags := map[string]string{"env": "staging"}
	err = pipelineStore.UpdatePipelineFields(otherPipeline.UUID, PipelineUpdate{Tags: otherPipelineTags})
	require.Nil(t, err)

	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdSix, nil))
	_, err = pipelineStore.CreatePipelineVersion(createPipelineVersion(otherPipeline.UUID, "other-v1", "other version", "", "", ""))
	require.Nil(t, err)

	otherVersionTags := map[string]string{"stage": "dev"}
	err = pipelineStore.UpdatePipelineVersionFields(DefaultFakePipelineIdSix, "", otherVersionTags)
	require.Nil(t, err)

	// Cascade-delete the first pipeline.
	err = pipelineStore.DeletePipelineAndVersions(pipeline.UUID)
	assert.Nil(t, err)

	_, err = pipelineStore.GetPipeline(pipeline.UUID)
	assert.NotNil(t, err)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())

	opts := list.EmptyOptions()
	versions, totalSize, _, err := pipelineStore.ListPipelineVersions(pipeline.UUID, opts, nil)
	assert.Nil(t, err)
	assert.Equal(t, 0, totalSize)
	assert.Equal(t, 0, len(versions))

	// With foreign_keys = ON, ON DELETE CASCADE removes the tag rows.
	loadedPipelineTags, err := pipelineStore.GetPipelineTags(pipeline.UUID)
	require.Nil(t, err)
	assert.Empty(t, loadedPipelineTags, "Pipeline tags should be removed by ON DELETE CASCADE")

	loadedVersionTags, err := pipelineStore.GetPipelineVersionTags(DefaultFakePipelineIdTwo)
	require.Nil(t, err)
	assert.Empty(t, loadedVersionTags, "Version tags should be removed by ON DELETE CASCADE")

	// The second pipeline, its version, and their tags must be untouched.
	survivedPipeline, err := pipelineStore.GetPipeline(otherPipeline.UUID)
	require.Nil(t, err)
	assert.Equal(t, otherPipeline.UUID, survivedPipeline.UUID)

	otherVersions, otherTotalSize, _, err := pipelineStore.ListPipelineVersions(otherPipeline.UUID, opts, nil)
	require.Nil(t, err)
	assert.Equal(t, 1, otherTotalSize)
	assert.Equal(t, 1, len(otherVersions))

	survivedPipelineTags, err := pipelineStore.GetPipelineTags(otherPipeline.UUID)
	require.Nil(t, err)
	assert.Equal(t, otherPipelineTags, survivedPipelineTags, "Other pipeline's tags must survive")

	survivedVersionTags, err := pipelineStore.GetPipelineVersionTags(DefaultFakePipelineIdSix)
	require.Nil(t, err)
	assert.Equal(t, otherVersionTags, survivedVersionTags, "Other version's tags must survive")
}

func TestDeletePipelineAndVersions_UnfinishedPipeline(t *testing.T) {
	db, d := NewFakeDBOrFatal()
	defer db.Close()
	store := NewPipelineStore(db, util.NewRealTime(), util.NewUUIDGenerator(), d)
	parent, version, err := store.CreatePipelineAndPipelineVersion(
		createPipeline("incomplete", "", ""), createPipelineVersion("", "initial", "", "", "", ""))
	require.NoError(t, err)
	require.Equal(t, model.PipelineCreating, parent.Status)
	require.NoError(t, store.DeletePipelineAndVersions(parent.UUID))
	_, err = store.GetPipelineWithStatus(parent.UUID, model.PipelineCreating)
	require.True(t, util.IsUserErrorCodeMatch(err, codes.NotFound))
	_, err = store.GetPipelineVersionWithStatus(version.UUID, model.PipelineVersionCreating)
	require.True(t, util.IsUserErrorCodeMatch(err, codes.NotFound))
}

func TestDeletePipelineAndVersions_NoPipeline(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	err := pipelineStore.DeletePipelineAndVersions("non-existent-id")
	assert.Nil(t, err)
}

// TestDeletePipelineAndVersions_RollbackOnPipelineDeleteFailure verifies
// atomicity: a failed pipeline DELETE rolls back the entire transaction.
func TestDeletePipelineAndVersions_RollbackOnPipelineDeleteFailure(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()

	db.SetMaxOpenConns(1)
	_, err := db.Exec("PRAGMA foreign_keys = ON")
	require.Nil(t, err)

	pipelineStore := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), testDialect)

	pipeline, err := pipelineStore.CreatePipeline(createPipeline("pipeline1", "test pipeline", "ns1"))
	require.Nil(t, err)

	pipelineTags := map[string]string{"env": "prod", "team": "ml"}
	err = pipelineStore.UpdatePipelineFields(pipeline.UUID, PipelineUpdate{Tags: pipelineTags})
	require.Nil(t, err)

	pipelineStore.SetUUIDGenerator(util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil))
	_, err = pipelineStore.CreatePipelineVersion(createPipelineVersion(pipeline.UUID, "v1", "version 1", "", "", ""))
	require.Nil(t, err)

	versionTags := map[string]string{"stage": "stable"}
	err = pipelineStore.UpdatePipelineVersionFields(DefaultFakePipelineIdTwo, "", versionTags)
	require.Nil(t, err)

	// Fail only the final DELETE, after the parent lock and version deletion.
	_, err = db.Exec(`CREATE TRIGGER fail_pipeline_delete BEFORE DELETE ON pipelines
		BEGIN SELECT RAISE(ABORT, 'simulated pipeline delete failure'); END`)
	require.NoError(t, err)

	err = pipelineStore.DeletePipelineAndVersions(pipeline.UUID)
	require.ErrorContains(t, err, "simulated pipeline delete failure")

	survivedPipeline, err := pipelineStore.GetPipelineWithStatus(pipeline.UUID, model.PipelineReady)
	require.Nil(t, err, "Pipeline row should survive because the transaction was rolled back")
	assert.Equal(t, pipeline.UUID, survivedPipeline.UUID)
	assert.Equal(t, model.PipelineReady, survivedPipeline.Status)

	opts := list.EmptyOptions()
	versions, totalSize, _, err := pipelineStore.ListPipelineVersions(pipeline.UUID, opts, nil)
	require.Nil(t, err)
	assert.Equal(t, 1, totalSize, "Version should survive because the transaction was rolled back")
	assert.Equal(t, 1, len(versions))
	assert.Equal(t, model.PipelineVersionReady, versions[0].Status)

	loadedPipelineTags, err := pipelineStore.GetPipelineTags(pipeline.UUID)
	require.Nil(t, err)
	assert.Equal(t, pipelineTags, loadedPipelineTags, "Pipeline tags should survive the rollback")

	loadedVersionTags, err := pipelineStore.GetPipelineVersionTags(DefaultFakePipelineIdTwo)
	require.Nil(t, err)
	assert.Equal(t, versionTags, loadedVersionTags, "Version tags should survive the rollback")
}

// TestCreatePipelineVersionReady_AtomicRollbackAndRetry verifies that a
// failed version-and-tag insertion leaves no partial SQL records and that
// retrying with the same pipeline and version name succeeds.
func TestCreatePipelineVersionReady_AtomicRollbackAndRetry(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()

	pipelineStore := NewPipelineStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil),
		testDialect,
	)

	_, err := pipelineStore.CreatePipeline(
		createPipeline("atomic-pipeline", "test pipeline", ""),
	)
	require.NoError(t, err)

	pipelineStore.uuid = util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineIdTwo, nil)

	pipelineVersion := createPipelineVersion(
		DefaultFakePipelineId,
		"atomic-version",
		"",
		"",
		"",
		"",
	)
	pipelineVersion.Status = model.PipelineVersionCreating
	pipelineVersion.Tags = map[string]string{
		"team": "ml",
		"env":  "test",
	}

	// Fail tag insertion after the pipeline version row has been inserted.
	_, err = db.Exec(`
CREATE TRIGGER fail_pipeline_version_tag_insert
BEFORE INSERT ON pipeline_version_tags
BEGIN
SELECT RAISE(ABORT, 'simulated tag insertion failure');
END
`)
	require.NoError(t, err)

	createdVersion, err := pipelineStore.CreatePipelineVersionReady(pipelineVersion)
	require.Error(t, err)
	assert.Nil(t, createdVersion)

	// Verify directly in SQL that the failed transaction left no version.
	var versionCount int
	err = db.QueryRow(
		`SELECT COUNT(*) FROM pipeline_versions WHERE PipelineId = ? AND Name = ?`,
		DefaultFakePipelineId,
		"atomic-version",
	).Scan(&versionCount)
	require.NoError(t, err)
	assert.Equal(t, 0, versionCount)

	// Verify directly in SQL that no tags were persisted either.
	var tagCount int
	err = db.QueryRow(
		`SELECT COUNT(*) FROM pipeline_version_tags WHERE PipelineVersionId = ?`,
		DefaultFakePipelineIdTwo,
	).Scan(&tagCount)
	require.NoError(t, err)
	assert.Equal(t, 0, tagCount)

	// Remove the failure trigger and retry with the same pipeline and version name.
	_, err = db.Exec(`DROP TRIGGER fail_pipeline_version_tag_insert`)
	require.NoError(t, err)

	retriedVersion, err := pipelineStore.CreatePipelineVersionReady(pipelineVersion)
	require.NoError(t, err)
	require.NotNil(t, retriedVersion)

	assert.Equal(t, DefaultFakePipelineIdTwo, retriedVersion.UUID)
	assert.Equal(t, model.PipelineVersionReady, retriedVersion.Status)

	expectedTags := map[string]string{
		"team": "ml",
		"env":  "test",
	}
	assert.Equal(t, expectedTags, retriedVersion.Tags)

	// Verify the persisted tags through the SQL-backed store.
	actualTags, err := pipelineStore.GetPipelineVersionTags(retriedVersion.UUID)
	require.NoError(t, err)
	assert.Equal(t, expectedTags, actualTags)
}
