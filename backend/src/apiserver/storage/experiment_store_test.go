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
	"fmt"
	"strings"
	"testing"
	"time"

	sq "github.com/Masterminds/squirrel"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/apiserver/filter"
	"github.com/kubeflow/pipelines/backend/src/apiserver/list"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
)

const (
	fakeID      = "123e4567-e89b-12d3-a456-426655440000"
	fakeIDTwo   = "123e4567-e89b-12d3-a456-426655440001"
	fakeIDThree = "123e4567-e89b-12d3-a456-426655440002"
	fakeIDFour  = "123e4567-e89b-12d3-a456-426655440003"
)

func squeezeSpaces(s string) string { return strings.Join(strings.Fields(s), " ") }

func normalizeSQL(s string) string {
	s = squeezeSpaces(s)
	s = strings.ReplaceAll(s, "`", "")
	s = strings.ReplaceAll(s, `"`, "")
	return strings.ToLower(s)
}

func createExperiment(name string) *model.Experiment {
	return createExperimentInNamespace(name, "")
}

func createExperimentInNamespace(name string, namespace string) *model.Experiment {
	return &model.Experiment{
		Name:        name,
		Description: fmt.Sprintf("My name is %s", name),
		Namespace:   namespace,
	}
}

func TestListExperiments_Pagination(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	experimentStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(fakeID, nil), testDialect)
	assert.Nil(t, err)
	experimentStore.CreateExperiment(createExperiment("experiment1"))
	experimentStore.uuid = util.NewFakeUUIDGeneratorOrFatal(fakeIDTwo, nil)
	experimentStore.CreateExperiment(createExperiment("experiment3"))
	experimentStore.uuid = util.NewFakeUUIDGeneratorOrFatal(fakeIDThree, nil)
	experimentStore.CreateExperiment(createExperiment("experiment4"))
	experimentStore.uuid = util.NewFakeUUIDGeneratorOrFatal(fakeIDFour, nil)
	experimentStore.CreateExperiment(createExperiment("experiment2"))
	expectedExperiment1 := &model.Experiment{
		UUID:                  fakeID,
		CreatedAtInSec:        1,
		LastRunCreatedAtInSec: 0,
		Name:                  "experiment1",
		Description:           "My name is experiment1",
		StorageState:          "AVAILABLE",
	}
	expectedExperiment4 := &model.Experiment{
		UUID:                  fakeIDFour,
		CreatedAtInSec:        4,
		LastRunCreatedAtInSec: 0,
		Name:                  "experiment2",
		Description:           "My name is experiment2",
		StorageState:          "AVAILABLE",
	}
	experimentsExpected := []*model.Experiment{expectedExperiment1, expectedExperiment4}
	opts, err := list.NewOptions(&model.Experiment{}, 2, "name", nil)
	assert.Nil(t, err)

	experiments, total_size, nextPageToken, err := experimentStore.ListExperiments(&model.FilterContext{}, opts)

	assert.Nil(t, err)
	assert.NotEmpty(t, nextPageToken)
	assert.Equal(t, experimentsExpected, experiments)
	assert.Equal(t, 4, total_size)

	expectedExperiment2 := &model.Experiment{
		UUID:                  fakeIDTwo,
		CreatedAtInSec:        2,
		LastRunCreatedAtInSec: 0,
		Name:                  "experiment3",
		Description:           "My name is experiment3",
		StorageState:          "AVAILABLE",
	}
	expectedExperiment3 := &model.Experiment{
		UUID:                  fakeIDThree,
		CreatedAtInSec:        3,
		LastRunCreatedAtInSec: 0,
		Name:                  "experiment4",
		Description:           "My name is experiment4",
		StorageState:          "AVAILABLE",
	}
	experimentsExpected2 := []*model.Experiment{expectedExperiment2, expectedExperiment3}

	opts, err = list.NewOptionsFromToken(nextPageToken, 2)
	assert.Nil(t, err)

	experiments, total_size, nextPageToken, err = experimentStore.ListExperiments(&model.FilterContext{}, opts)
	assert.Nil(t, err)
	assert.Empty(t, nextPageToken)
	assert.Equal(t, 4, total_size)
	assert.Equal(t, experimentsExpected2, experiments)
}

func TestListExperiments_Pagination_Descend(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	experimentStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(fakeID, nil), testDialect)
	assert.Nil(t, err)
	experimentStore.CreateExperiment(createExperiment("experiment1"))
	experimentStore.uuid = util.NewFakeUUIDGeneratorOrFatal(fakeIDTwo, nil)
	experimentStore.CreateExperiment(createExperiment("experiment3"))
	experimentStore.uuid = util.NewFakeUUIDGeneratorOrFatal(fakeIDThree, nil)
	experimentStore.CreateExperiment(createExperiment("experiment4"))
	experimentStore.uuid = util.NewFakeUUIDGeneratorOrFatal(fakeIDFour, nil)
	experimentStore.CreateExperiment(createExperiment("experiment2"))

	expectedExperiment2 := &model.Experiment{
		UUID:           fakeIDTwo,
		CreatedAtInSec: 2,
		Name:           "experiment3",
		Description:    "My name is experiment3",
		StorageState:   "AVAILABLE",
	}
	expectedExperiment3 := &model.Experiment{
		UUID:           fakeIDThree,
		CreatedAtInSec: 3,
		Name:           "experiment4",
		Description:    "My name is experiment4",
		StorageState:   "AVAILABLE",
	}
	experimentsExpected := []*model.Experiment{expectedExperiment3, expectedExperiment2}

	opts, err := list.NewOptions(&model.Experiment{}, 2, "name desc", nil)
	assert.Nil(t, err)
	experiments, total_size, nextPageToken, err := experimentStore.ListExperiments(&model.FilterContext{}, opts)

	assert.Nil(t, err)
	assert.NotEmpty(t, nextPageToken)
	assert.Equal(t, 4, total_size)
	assert.Equal(t, experimentsExpected, experiments)

	expectedExperiment1 := &model.Experiment{
		UUID:           fakeID,
		CreatedAtInSec: 1,
		Name:           "experiment1",
		Description:    "My name is experiment1",
		StorageState:   "AVAILABLE",
	}
	expectedExperiment4 := &model.Experiment{
		UUID:           fakeIDFour,
		CreatedAtInSec: 4,
		Name:           "experiment2",
		Description:    "My name is experiment2",
		StorageState:   "AVAILABLE",
	}
	experimentsExpected2 := []*model.Experiment{expectedExperiment4, expectedExperiment1}

	opts, err = list.NewOptionsFromToken(nextPageToken, 2)
	assert.Nil(t, err)

	experiments, total_size, nextPageToken, err = experimentStore.ListExperiments(&model.FilterContext{}, opts)
	assert.Nil(t, err)
	assert.Empty(t, nextPageToken)
	assert.Equal(t, 4, total_size)
	assert.Equal(t, experimentsExpected2, experiments)
}

func TestListExperiments_Pagination_LessThanPageSize(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	experimentStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(fakeID, nil), testDialect)
	assert.Nil(t, err)
	experimentStore.CreateExperiment(createExperiment("experiment1"))
	expectedExperiment1 := &model.Experiment{
		UUID:           fakeID,
		CreatedAtInSec: 1,
		Name:           "experiment1",
		Description:    "My name is experiment1",
		StorageState:   "AVAILABLE",
	}
	experimentsExpected := []*model.Experiment{expectedExperiment1}

	opts, err := list.NewOptions(&model.Experiment{}, 2, "", nil)
	assert.Nil(t, err)

	experiments, total_size, nextPageToken, err := experimentStore.ListExperiments(&model.FilterContext{}, opts)
	assert.Nil(t, err)
	assert.Equal(t, "", nextPageToken)
	assert.Equal(t, 1, total_size)
	assert.Equal(t, experimentsExpected, experiments)
}

func TestListExperimentsError(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	experimentStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(fakeID, nil), testDialect)
	assert.Nil(t, err)
	db.Close()

	opts, err := list.NewOptions(&model.Experiment{}, 2, "", nil)
	assert.Nil(t, err)
	_, _, _, err = experimentStore.ListExperiments(&model.FilterContext{}, opts)
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode())
}

func TestGetExperiment(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	experimentStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(fakeID, nil), testDialect)
	assert.Nil(t, err)
	experimentStore.CreateExperiment(createExperiment("experiment1"))
	experimentExpected := model.Experiment{
		UUID:           fakeID,
		CreatedAtInSec: 1,
		Name:           "experiment1",
		Description:    "My name is experiment1",
		StorageState:   "AVAILABLE",
	}

	experiment, err := experimentStore.GetExperiment(fakeID)
	assert.Nil(t, err)
	assert.Equal(t, experimentExpected, *experiment, "Got unexpected experiment")
}

func TestGetExperiment_NotFoundError(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	experimentStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(fakeID, nil), testDialect)
	assert.Nil(t, err)

	_, err = experimentStore.GetExperiment(fakeID)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode(),
		"Expected get experiment to return not found")
}

func TestGetExperiment_InternalError(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	experimentStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(fakeID, nil), testDialect)
	assert.Nil(t, err)
	db.Close()
	_, err = experimentStore.GetExperiment("123")
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode(),
		"Expected get experiment to return internal error")
}

func TestCreateExperiment(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	experimentStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(fakeID, nil), testDialect)
	assert.Nil(t, err)
	experimentExpected := model.Experiment{
		UUID:           fakeID,
		CreatedAtInSec: 1,
		Name:           "experiment1",
		Description:    "My name is experiment1",
		StorageState:   "AVAILABLE",
	}

	experiment := createExperiment("experiment1")
	experiment, err = experimentStore.CreateExperiment(experiment)
	assert.Nil(t, err)
	assert.Equal(t, experimentExpected, *experiment, "Got unexpected experiment")
}

func TestCreateExperiment_DifferentNamespaces(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	experimentStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(fakeID, nil), testDialect)
	assert.Nil(t, err)
	experimentExpected := model.Experiment{
		UUID:           fakeID,
		CreatedAtInSec: 1,
		Name:           "experiment1",
		Description:    "My name is experiment1",
		Namespace:      "namespace1",
		StorageState:   "AVAILABLE",
	}

	experiment := createExperimentInNamespace("experiment1", "namespace1")
	experiment, err = experimentStore.CreateExperiment(experiment)
	assert.Nil(t, err)
	assert.Equal(t, experimentExpected, *experiment, "Got unexpected experiment")

	experimentStore, err = NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(fakeIDTwo, nil), testDialect)
	assert.Nil(t, err)
	experiment = createExperimentInNamespace("experiment1", "namespace2")
	experimentExpected = model.Experiment{
		UUID:           fakeIDTwo,
		CreatedAtInSec: 1,
		Name:           "experiment1",
		Description:    "My name is experiment1",
		Namespace:      "namespace2",
		StorageState:   "AVAILABLE",
	}

	experiment, err = experimentStore.CreateExperiment(experiment)
	assert.Nil(t, err)
	assert.Equal(t, experimentExpected, *experiment, "Got unexpected experiment")
}

func TestCreateExperiment_DuplicatedKey(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	experimentStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(fakeID, nil), testDialect)
	assert.Nil(t, err)
	experiment := createExperiment("experiment1")
	_, err = experimentStore.CreateExperiment(experiment)
	assert.Nil(t, err)

	experimentStore, err = NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(fakeIDTwo, nil), testDialect)
	assert.Nil(t, err)
	_, err = experimentStore.CreateExperiment(experiment)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "The name experiment1 already exist")
}

// TestCreateExperiment_CaseVariantDuplicateRejected guards the scoped
// case-insensitive uniqueness fix requested in
// https://github.com/kubeflow/pipelines/pull/12379#discussion_r3936849356:
// on PostgreSQL, a raw-Name unique index alone lets "Foo" and "foo" coexist
// in the same namespace, even though case-insensitive name filtering and
// GetExperimentByNameNamespace treat them as the same name. The fix is a
// UNIQUE index on (LOWER(Name), Namespace) built in
// client_manager.createExpressionIndexes, which only runs for the pgx
// dialect. There is no real PostgreSQL connection available in this test
// package (see NewFakeDBOrFatal), so this test builds the same index shape
// against the SQLite fake DB -- SQLite also supports unique expression
// indexes -- to verify the storage-layer behavior a caller would see once
// that index exists, without depending on client_manager or a live
// PostgreSQL server.
func TestCreateExperiment_CaseVariantDuplicateRejected(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	_, err := db.Exec(`CREATE UNIQUE INDEX idx_experiments_lower_name_namespace_uniq ON experiments (LOWER(Name), Namespace)`)
	require.NoError(t, err)

	experimentStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(fakeID, nil), testDialect)
	assert.Nil(t, err)
	_, err = experimentStore.CreateExperiment(createExperiment("Foo"))
	assert.Nil(t, err)

	experimentStore, err = NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(fakeIDTwo, nil), testDialect)
	assert.Nil(t, err)
	_, err = experimentStore.CreateExperiment(createExperiment("foo"))
	require.Error(t, err)
	userErr, ok := err.(*util.UserError)
	require.True(t, ok, "expected a *util.UserError, got %T", err)
	assert.Equal(t, codes.AlreadyExists, userErr.ExternalStatusCode())
}

// TestGetExperimentByNameNamespace_CaseInsensitive guards the read-path half
// of the fix from https://github.com/kubeflow/pipelines/pull/12379#discussion_r3936849356:
// once creation enforces LOWER(Name) uniqueness within a scope, exact-name
// lookups must use the same case-insensitive equivalence, otherwise a lookup
// for "foo" would not find a record stored as "Foo".
func TestGetExperimentByNameNamespace_CaseInsensitive(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	experimentStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(fakeID, nil), testDialect)
	assert.Nil(t, err)
	_, err = experimentStore.CreateExperiment(createExperimentInNamespace("Foo", "ns1"))
	assert.Nil(t, err)

	experiment, err := experimentStore.GetExperimentByNameNamespace("foo", "ns1")
	assert.Nil(t, err)
	assert.Equal(t, "Foo", experiment.Name)
}

func TestCreateExperiment_InternalServerError(t *testing.T) {
	experiment := &model.Experiment{Name: "Experiment123"}
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	experimentStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(fakeID, nil), testDialect)
	assert.Nil(t, err)
	db.Close()

	_, err = experimentStore.CreateExperiment(experiment)
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode(),
		"Expected create experiment to return error")
}

func TestCreateExperiment_CreateUUIDFailure(t *testing.T) {
	experiment := &model.Experiment{Name: "Experiment123"}
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	experimentStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(fakeID, errors.New("error")), testDialect)
	assert.Nil(t, err)
	db.Close()

	_, err = experimentStore.CreateExperiment(experiment)
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode(),
		"Failed to create an experiment id")
}

func TestDeleteExperiment(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	experimentStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(fakeID, nil), testDialect)
	assert.Nil(t, err)
	experimentStore.CreateExperiment(createExperiment("experiment1"))
	experiment, err := experimentStore.GetExperiment(fakeID)
	assert.Nil(t, err)
	assert.NotNil(t, experiment)

	err = experimentStore.DeleteExperiment(fakeID)
	assert.Nil(t, err)
	_, err = experimentStore.GetExperiment(fakeID)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestDeleteExperiment_ResourceReferences(t *testing.T) {
	db, d := NewFakeDBOrFatal()
	defer db.Close()

	store, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(fakeID, nil), d)
	require.NoError(t, err)
	_, err = store.CreateExperiment(createExperiment("experiment1"))
	require.NoError(t, err)

	store.uuid = util.NewFakeUUIDGeneratorOrFatal(fakeIDTwo, nil)
	_, err = store.CreateExperiment(createExperiment("experiment2"))
	require.NoError(t, err)

	refs := NewResourceReferenceStore(db, nil, d)
	tx, err := db.Begin()
	require.NoError(t, err)
	require.NoError(t, refs.CreateResourceReferences(tx, []*model.ResourceReference{
		{ResourceUUID: "linked-run", ResourceType: model.RunResourceType, ReferenceUUID: fakeID, ReferenceType: model.ExperimentResourceType, Relationship: model.OwnerRelationship},
		{ResourceUUID: fakeID, ResourceType: model.ExperimentResourceType, ReferenceUUID: fakeIDTwo, ReferenceType: model.ExperimentResourceType, Relationship: model.OwnerRelationship},
		{ResourceUUID: fakeID, ResourceType: model.RunResourceType, ReferenceUUID: fakeIDTwo, ReferenceType: model.ExperimentResourceType, Relationship: model.OwnerRelationship},
		{ResourceUUID: "unrelated-run", ResourceType: model.RunResourceType, ReferenceUUID: fakeIDTwo, ReferenceType: model.ExperimentResourceType, Relationship: model.OwnerRelationship},
	}))
	require.NoError(t, tx.Commit())

	require.NoError(t, store.DeleteExperiment(fakeID))

	_, err = refs.GetResourceReference("linked-run", model.RunResourceType, model.ExperimentResourceType)
	require.Error(t, err)
	_, err = refs.GetResourceReference(fakeID, model.ExperimentResourceType, model.ExperimentResourceType)
	require.Error(t, err)
	_, err = refs.GetResourceReference(fakeID, model.RunResourceType, model.ExperimentResourceType)
	require.NoError(t, err)
	_, err = refs.GetResourceReference("unrelated-run", model.RunResourceType, model.ExperimentResourceType)
	require.NoError(t, err)
}
func TestDeleteExperiment_InternalError(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	experimentStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(fakeID, nil), testDialect)
	assert.Nil(t, err)
	experimentStore.CreateExperiment(createExperiment("experiment1"))
	experiment, err := experimentStore.GetExperiment(fakeID)
	assert.Nil(t, err)
	assert.NotNil(t, experiment)

	db.Close()
	err = experimentStore.DeleteExperiment(fakeID)
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode(),
		"Expected delete experiment to return internal error")
}

func TestListExperiments_Filtering(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	experimentStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(fakeID, nil), testDialect)
	assert.Nil(t, err)
	experimentStore.CreateExperiment(createExperiment("experiment1"))
	experimentStore.uuid = util.NewFakeUUIDGeneratorOrFatal(fakeIDTwo, nil)
	experimentStore.CreateExperiment(createExperiment("experiment2"))
	experimentStore.uuid = util.NewFakeUUIDGeneratorOrFatal(fakeIDThree, nil)
	experimentStore.CreateExperiment(createExperiment("experiment3"))
	experimentStore.uuid = util.NewFakeUUIDGeneratorOrFatal(fakeIDFour, nil)
	experimentStore.CreateExperiment(createExperiment("experiment4"))

	filterProto := &apiv2.Filter{
		Predicates: []*apiv2.Predicate{
			{
				Key:       "name",
				Operation: apiv2.Predicate_IN,
				Value: &apiv2.Predicate_StringValues_{
					StringValues: &apiv2.Predicate_StringValues{
						Values: []string{"experiment2", "experiment4", "experiment3"},
					},
				},
			},
		},
	}
	newFilter, _ := filter.New(filterProto)

	opts, err := list.NewOptions(&model.Experiment{}, 2, "id", newFilter)
	assert.Nil(t, err)
	experiments, total_size, nextPageToken, err := experimentStore.ListExperiments(&model.FilterContext{}, opts)

	expected := []*model.Experiment{
		{
			UUID:           fakeIDTwo,
			CreatedAtInSec: 2,
			Name:           "experiment2",
			Description:    "My name is experiment2",
			StorageState:   "AVAILABLE",
		},
		{
			UUID:           fakeIDThree,
			CreatedAtInSec: 3,
			Name:           "experiment3",
			Description:    "My name is experiment3",
			StorageState:   "AVAILABLE",
		},
	}

	assert.Nil(t, err)
	assert.NotEqual(t, "", nextPageToken)
	assert.Equal(t, expected, experiments)
	assert.Equal(t, 3, total_size)

	// Next page should give experiment4.
	opts, err = list.NewOptionsFromToken(nextPageToken, 2)
	assert.Nil(t, err)

	experiments, total_size, nextPageToken, err = experimentStore.ListExperiments(&model.FilterContext{}, opts)

	expected = []*model.Experiment{
		{
			UUID:           fakeIDFour,
			CreatedAtInSec: 4,
			Name:           "experiment4",
			Description:    "My name is experiment4",
			StorageState:   "AVAILABLE",
		},
	}

	assert.Nil(t, err)
	// No more pages.
	assert.Equal(t, "", nextPageToken)
	assert.Equal(t, expected, experiments)
	assert.Equal(t, 3, total_size)
}

func TestArchiveExperiment_InternalError(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	experimentStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(fakeID, nil), testDialect)
	assert.Nil(t, err)
	experimentStore.CreateExperiment(createExperiment("experiment1"))
	db.Close()

	err = experimentStore.ArchiveExperiment(fakeID, nil)
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode(),
		"Expected archive experiment to return internal error")
}

func TestArchiveAndUnarchiveExperiment(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()

	// Initial state: 1 experiment and 2 runs in it.
	// The experiment is unarchived.
	// One run is archived and the other is not.
	experimentStore, err := NewExperimentStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(fakeID, nil),
		testDialect,
	)
	assert.Nil(t, err)
	experimentStore.CreateExperiment(
		createExperiment("experiment1"),
	)
	runStore := NewRunStore(db, util.NewFakeTimeForEpoch(), testDialect)
	run1 := &model.Run{
		UUID:         "1",
		DisplayName:  "run1",
		K8SName:      "run1",
		StorageState: model.StorageStateAvailableV1,
		Namespace:    "n1",
		ExperimentId: fakeID,
		RunDetails: model.RunDetails{
			CreatedAtInSec:          1,
			ScheduledAtInSec:        1,
			State:                   "RUNNING",
			WorkflowRuntimeManifest: "workflow1",
		},
		PipelineSpec: model.PipelineSpec{},
	}
	run2 := &model.Run{
		UUID:         "2",
		DisplayName:  "run2",
		K8SName:      "run2",
		StorageState: model.StorageStateArchivedV1,
		Namespace:    "n1",
		ExperimentId: fakeID,
		RunDetails: model.RunDetails{
			CreatedAtInSec:          2,
			ScheduledAtInSec:        2,
			State:                   "FINISHED",
			WorkflowRuntimeManifest: "workflow1",
		},
		PipelineSpec: model.PipelineSpec{},
	}
	_, err = runStore.CreateRun(run1)
	require.NoError(t, err)
	_, err = runStore.CreateRun(run2)
	require.NoError(t, err)
	opts, err := list.NewOptions(&model.Run{}, 10, "id", nil)
	require.NoError(t, err)
	runs, totalRunSize, _, err := runStore.ListRuns(&model.FilterContext{ReferenceKey: &model.ReferenceKey{Type: model.ExperimentResourceType, ID: fakeID}}, opts, false)
	assert.Nil(t, err)
	assert.Equal(t, 2, totalRunSize)
	assert.Equal(t, apiv2.Run_AVAILABLE.String(), string(runs[0].StorageState.ToV2()))
	assert.Equal(t, apiv2.Run_ARCHIVED.String(), string(runs[1].StorageState.ToV2()))
	assert.Equal(t, apiv2.Run_AVAILABLE.String(), runs[0].StorageState.ToString())
	assert.Equal(t, apiv2.Run_ARCHIVED.String(), runs[1].StorageState.ToString())

	jobStore := NewJobStore(db, util.NewFakeTimeForEpoch(), nil, testDialect)
	job1 := &model.Job{
		UUID:        "1",
		DisplayName: "pp 1",
		K8SName:     "pp1",
		Namespace:   "n1",
		Enabled:     true,
		Conditions:  "ENABLED",
		Trigger: model.Trigger{
			PeriodicSchedule: model.PeriodicSchedule{
				PeriodicScheduleStartTimeInSec: util.Int64Pointer(1),
				PeriodicScheduleEndTimeInSec:   util.Int64Pointer(2),
				IntervalSecond:                 util.Int64Pointer(3),
			},
		},
		CreatedAtInSec: 1,
		UpdatedAtInSec: 1,
		ExperimentId:   fakeID,
	}
	job2 := &model.Job{
		UUID:        "2",
		DisplayName: "pp 2",
		K8SName:     "pp2",
		Namespace:   "n1",
		Conditions:  "ready",
		Trigger: model.Trigger{
			CronSchedule: model.CronSchedule{
				CronScheduleStartTimeInSec: util.Int64Pointer(1),
				CronScheduleEndTimeInSec:   util.Int64Pointer(2),
				Cron:                       util.StringPointer("1 * *"),
			},
		},
		NoCatchup:      true,
		Enabled:        false,
		CreatedAtInSec: 2,
		UpdatedAtInSec: 2,
		ExperimentId:   fakeID,
	}
	jobStore.CreateJob(job1)
	jobStore.CreateJob(job2)

	// Archive experiment and verify the experiment and two runs in it are all archived.
	err = experimentStore.ArchiveExperiment(fakeID, map[string]int64{"1": 1, "2": 1})
	assert.Nil(t, err)
	exp, err := experimentStore.GetExperiment(fakeID)
	assert.Nil(t, err)
	assert.Equal(t, "ARCHIVED", exp.StorageState.ToString())
	opts, err = list.NewOptions(&model.Run{}, 10, "id", nil)
	require.NoError(t, err)
	runs, totalRunSize, _, err = runStore.ListRuns(&model.FilterContext{ReferenceKey: &model.ReferenceKey{Type: model.ExperimentResourceType, ID: fakeID}}, opts, false)
	assert.Nil(t, err)
	assert.Equal(t, 2, totalRunSize)
	assert.Equal(t, apiv2.Run_ARCHIVED.String(), string(runs[0].StorageState.ToV2()))
	assert.Equal(t, apiv2.Run_ARCHIVED.String(), string(runs[1].StorageState.ToV2()))
	assert.Equal(t, apiv2.Run_ARCHIVED.String(), runs[0].StorageState.ToString())
	assert.Equal(t, apiv2.Run_ARCHIVED.String(), runs[1].StorageState.ToString())
	jobs, total_job_size, _, err := jobStore.ListJobs(&model.FilterContext{ReferenceKey: &model.ReferenceKey{Type: model.ExperimentResourceType, ID: fakeID}}, opts)
	assert.Nil(t, err)
	assert.Equal(t, 2, total_job_size)
	assert.Equal(t, false, jobs[0].Enabled)
	assert.Equal(t, false, jobs[1].Enabled)

	// Unarchive the experiment, and verify the experiment is unarchived while two runs in it stay archived.
	err = experimentStore.UnarchiveExperiment(fakeID)
	assert.Nil(t, err)
	exp, err = experimentStore.GetExperiment(fakeID)
	assert.Nil(t, err)
	assert.Equal(t, "AVAILABLE", exp.StorageState.ToString())
	runs, totalRunSize, _, err = runStore.ListRuns(&model.FilterContext{ReferenceKey: &model.ReferenceKey{Type: model.ExperimentResourceType, ID: fakeID}}, opts, false)
	assert.Nil(t, err)
	assert.Equal(t, totalRunSize, 2)
	assert.Equal(t, apiv2.Run_ARCHIVED.String(), string(runs[0].StorageState.ToV2()))
	assert.Equal(t, apiv2.Run_ARCHIVED.String(), string(runs[1].StorageState.ToV2()))
	assert.Equal(t, apiv2.Run_ARCHIVED.String(), runs[0].StorageState.ToString())
	assert.Equal(t, apiv2.Run_ARCHIVED.String(), runs[1].StorageState.ToString())
	jobs, total_job_size, _, err = jobStore.ListJobs(&model.FilterContext{ReferenceKey: &model.ReferenceKey{Type: model.ExperimentResourceType, ID: fakeID}}, opts)
	assert.Nil(t, err)
	assert.Equal(t, total_job_size, 2)
	assert.Equal(t, false, jobs[0].Enabled)
	assert.Equal(t, false, jobs[1].Enabled)
}

// TestArchiveExperiment_DisablesJobsWithExperimentUUIDOnly verifies that jobs which have
// ExperimentUUID set but no resource_references rows are also disabled when the experiment
// is archived. This is the v2-style job shape that CreateJob() produces.
func TestArchiveExperiment_DisablesJobsWithExperimentUUIDOnly(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()

	experimentStore, err := NewExperimentStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(fakeID, nil),
		testDialect,
	)
	assert.Nil(t, err)
	experimentStore.CreateExperiment(createExperiment("experiment1"))

	jobStore := NewJobStore(db, util.NewFakeTimeForEpoch(), nil, testDialect)
	// v2-style job: ExperimentId (→ ExperimentUUID column) is set, no resource_references row.
	job := &model.Job{
		UUID:        "job-v2-only",
		DisplayName: "v2 job",
		K8SName:     "v2job",
		Namespace:   "n1",
		Enabled:     true,
		Conditions:  "ENABLED",
		Trigger: model.Trigger{
			PeriodicSchedule: model.PeriodicSchedule{
				IntervalSecond: util.Int64Pointer(60),
			},
		},
		CreatedAtInSec: 1,
		UpdatedAtInSec: 1,
		ExperimentId:   fakeID,
		// Deliberately leave ResourceReferences nil so no resource_references row is created.
		ResourceReferences: nil,
	}
	_, err = jobStore.CreateJob(job)
	assert.Nil(t, err)

	err = experimentStore.ArchiveExperiment(fakeID, map[string]int64{"job-v2-only": 1})
	assert.Nil(t, err)

	opts, _ := list.NewOptions(&model.Job{}, 10, "id", nil)
	jobs, _, _, err := jobStore.ListJobs(&model.FilterContext{ReferenceKey: &model.ReferenceKey{Type: model.ExperimentResourceType, ID: fakeID}}, opts)
	assert.Nil(t, err)
	assert.Len(t, jobs, 1)
	assert.False(t, jobs[0].Enabled, "v2-style job with ExperimentUUID but no resource_references row must be disabled on experiment archive")
}

func TestUnarchiveExperiment_InternalError(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	experimentStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(fakeID, nil), testDialect)
	assert.Nil(t, err)
	db.Close()

	err = experimentStore.UnarchiveExperiment(fakeID)
	assert.Equal(t, codes.Internal, err.(*util.UserError).ExternalStatusCode(),
		"Expected unarchive experiment to return internal error")
}

// TestArchiveExperiment_PlaceholderNumbering verifies that the ArchiveExperiment
// query pattern (using string templates with ? placeholders) correctly generates
// dialect-specific placeholder syntax when calling ToSql().
//
// This test addresses the concern raised in:
// https://github.com/kubeflow/pipelines/pull/11472#discussion_r1937042595
//
// It ensures that:
// - MySQL uses ? placeholders
// - PostgreSQL uses $1, $2, $3... in the correct sequential order
// - Subquery placeholders don't conflict with outer query placeholders
func TestArchiveExperiment_PlaceholderNumbering(t *testing.T) {
	dialects := []dialect.DBDialect{
		dialect.NewDBDialect("mysql"),
		dialect.NewDBDialect("pgx"),
	}

	// Test data
	expID := "exp-123"

	// Define test cases for each query generated by ArchiveExperiment
	type queryCase struct {
		name      string
		wantBase  string              // base SQL prefix (dialect-agnostic, normalized)
		wantFrag  map[string][]string // dialect -> fragments to verify
		wantArgsN int                 // expected argument count
	}

	cases := []queryCase{
		{
			name:     "archive_experiment",
			wantBase: "update experiments set storagestate =",
			wantFrag: map[string][]string{
				"mysql": {"storagestate = ?", "uuid = ?"},
				"pgx":   {"storagestate = $1", "uuid = $2"},
			},
			wantArgsN: 2,
		},
		{
			name:     "archive_runs_with_subquery",
			wantBase: "update run_details set storagestate =",
			wantFrag: map[string][]string{
				"mysql": {
					"storagestate = ?",
					"uuid in (select resourceuuid",
					"referencetype = ?",
					"referenceuuid = ?",
					"resourcetype = ?",
				},
				"pgx": {
					"storagestate = $1",
					"uuid in (select resourceuuid",
					"referencetype = $2",
					"referenceuuid = $3",
					"resourcetype = $4",
				},
			},
			wantArgsN: 4,
		},
		{
			name:     "lock_archive_jobs",
			wantBase: "select uuid from jobs",
			wantFrag: map[string][]string{
				"mysql": {"experimentuuid = ?", "referencetype = ?", "referenceuuid = ?", "resourcetype = ?"},
				"pgx":   {"experimentuuid = $1", "referencetype = $2", "referenceuuid = $3", "resourcetype = $4"},
			},
			wantArgsN: 4,
		},
	}

	for _, dl := range dialects {
		t.Run(dl.Name(), func(t *testing.T) {
			qb := dl.QueryBuilder()
			q := dl.QuoteIdentifier

			// Build the subquery template (same pattern as experiment_store.go:343-350)
			resourceReferenceSubquery := fmt.Sprintf(
				"SELECT %s FROM %s WHERE %s = ? AND %s = ? AND %s = ?",
				q("ResourceUUID"),
				q("resource_references"),
				q("ReferenceType"),
				q("ReferenceUUID"),
				q("ResourceType"),
			)

			// Query 1: Archive Experiment (lines 352-358 in experiment_store.go)
			t.Run(cases[0].name, func(t *testing.T) {
				sql, args, err := qb.
					Update(q("experiments")).
					SetMap(sq.Eq{
						q("StorageState"): model.StorageStateArchived.ToString(),
					}).
					Where(sq.Eq{q("UUID"): expID}).
					ToSql()

				require.NoError(t, err)
				require.Len(t, args, cases[0].wantArgsN)

				normalized := normalizeSQL(sql)
				require.True(t, strings.HasPrefix(normalized, cases[0].wantBase),
					"SQL should start with: %s\nGot: %s", cases[0].wantBase, normalized)

				for _, frag := range cases[0].wantFrag[dl.Name()] {
					require.Containsf(t, normalized, frag,
						"SQL should contain fragment: %s\nFull SQL: %s", frag, normalized)
				}
			})

			// Query 2: Archive Runs via resource_references (lines 364-373 in experiment_store.go)
			t.Run(cases[1].name, func(t *testing.T) {
				sql, args, err := qb.
					Update(q("run_details")).
					SetMap(sq.Eq{q("StorageState"): model.StorageStateArchived.ToString()}).
					Where(sq.Expr(
						fmt.Sprintf("%s IN (%s)", q("UUID"), resourceReferenceSubquery),
						model.ExperimentResourceType, // ReferenceType
						expID,                        // ReferenceUUID
						model.RunResourceType,        // ResourceType
					)).
					ToSql()

				require.NoError(t, err)
				require.Len(t, args, cases[1].wantArgsN)

				normalized := normalizeSQL(sql)
				require.True(t, strings.HasPrefix(normalized, cases[1].wantBase),
					"SQL should start with: %s\nGot: %s", cases[1].wantBase, normalized)

				for _, frag := range cases[1].wantFrag[dl.Name()] {
					require.Containsf(t, normalized, frag,
						"SQL should contain fragment: %s\nFull SQL: %s", frag, normalized)
				}
			})

			// The membership query is also used to page through Kubernetes patch targets.
			t.Run(cases[2].name, func(t *testing.T) {
				sql, args, err := archiveJobQuery(dl, expID, "UUID").ToSql()
				require.NoError(t, err)
				require.Len(t, args, cases[2].wantArgsN)

				normalized := normalizeSQL(sql)
				require.True(t, strings.HasPrefix(normalized, cases[2].wantBase),
					"SQL should start with: %s\nGot: %s", cases[2].wantBase, normalized)

				for _, frag := range cases[2].wantFrag[dl.Name()] {
					require.Containsf(t, normalized, frag,
						"SQL should contain fragment: %s\nFull SQL: %s", frag, normalized)
				}
			})
		})
	}
}

type settableClock struct{ sec int64 }

func (c *settableClock) Now() time.Time { return time.Unix(c.sec, 0).UTC() }

// Regression: runs archived through ArchiveExperiment must get ArchivedAtInSec,
// otherwise the GC delete pass falls back to FinishedAtInSec and removes old
// runs right after their experiment is archived, ignoring
// ARCHIVED_RUNS_RETENTION_TIME.
func TestArchiveExperiment_StampsArchivedAtForRetention(t *testing.T) {
	db, d := NewFakeDBOrFatal()
	defer db.Close()
	testArchiveExperimentRetention(t, db, d)
}

// Runs the same scenario on the MySQL and PostgreSQL databases that backend
// CI supplies through KFP_RECURRING_{MYSQL,POSTGRES}_TEST_DSN; skips locally
// when the DSN is not set.
func TestArchiveExperiment_StampsArchivedAtForRetentionProductionDatabases(t *testing.T) {
	for _, driver := range []string{"mysql", "pgx"} {
		t.Run(driver, func(t *testing.T) {
			dbs, d := recurringIntegrationDatabases(t, driver)
			testArchiveExperimentRetention(t, dbs[0], d)
		})
	}
}

func testArchiveExperimentRetention(t *testing.T, db *sql.DB, d dialect.DBDialect) {
	const (
		day       = int64(24 * 60 * 60)
		retention = 30 * day
		today     = 1000 * day
	)
	clock := &settableClock{sec: today - 10*day}
	var expStore *ExperimentStore
	for id, name := range map[string]string{fakeID: "exp", fakeIDTwo: "other"} {
		s, err := NewExperimentStore(db, clock, util.NewFakeUUIDGeneratorOrFatal(id, nil), d)
		require.NoError(t, err)
		_, err = s.CreateExperiment(&model.Experiment{Name: name, Namespace: "ns"})
		require.NoError(t, err)
		if id == fakeID {
			expStore = s
		}
	}
	runStore := NewRunStore(db, clock, d)
	// Every finished run finished long ago, so the legacy FinishedAtInSec
	// fallback treats it as expired the moment it is archived.
	runs := map[string]string{
		"archived-earlier":      fakeID, // archived on its own 10 days before the experiment
		"by-experiment-uuid-1":  fakeID,
		"by-experiment-uuid-2":  fakeID,
		"by-resource-reference": "", // v1 run linked only through resource_references
		"still-running":         fakeID,
		"archived-individually": fakeIDTwo,
		"unrelated":             fakeIDTwo,
	}
	for id, expID := range runs {
		details := model.RunDetails{
			CreatedAtInSec:  1,
			FinishedAtInSec: 100,
			State:           model.RuntimeStateSucceeded,
			Conditions:      string(model.RuntimeStateSucceededV1),
		}
		if id == "still-running" {
			details = model.RunDetails{CreatedAtInSec: 1, State: model.RuntimeStateRunning, Conditions: string(model.RuntimeStateRunningV1)}
		}
		_, err := runStore.CreateRun(&model.Run{
			UUID: id, K8SName: id, DisplayName: id, Namespace: "ns",
			ExperimentId: expID, StorageState: model.StorageStateAvailable,
			RunDetails: details,
		})
		require.NoError(t, err)
	}
	tx, err := db.Begin()
	require.NoError(t, err)
	require.NoError(t, NewResourceReferenceStore(db, nil, d).CreateResourceReferences(tx, []*model.ResourceReference{{
		ResourceUUID: "by-resource-reference", ResourceType: model.RunResourceType,
		ReferenceUUID: fakeID, ReferenceName: "exp", ReferenceType: model.ExperimentResourceType,
		Relationship: model.OwnerRelationship,
	}}))
	require.NoError(t, tx.Commit())

	require.NoError(t, runStore.ArchiveRun("archived-earlier"))
	clock.sec = today
	require.NoError(t, runStore.ArchiveRun("archived-individually"))
	require.NoError(t, expStore.ArchiveExperiment(fakeID, nil))
	clock.sec = today + day
	require.NoError(t, expStore.ArchiveExperiment(fakeID, nil)) // repeated archival must not move timestamps

	wantArchivedAt := map[string]int64{
		"archived-earlier":      today - 10*day,
		"by-experiment-uuid-1":  today,
		"by-experiment-uuid-2":  today,
		"by-resource-reference": today,
		"still-running":         today, // stamped, but GC never deletes an unfinished run
		"archived-individually": today,
		"unrelated":             0,
	}
	for id, want := range wantArchivedAt {
		run, err := runStore.GetRun(id, false)
		require.NoError(t, err)
		assert.Equal(t, want, run.ArchivedAtInSec, "ArchivedAtInSec of %s", id)
	}

	deletedSoFar := map[string]bool{}
	for _, step := range []struct {
		now     int64
		deletes []string
	}{
		{today + day, nil}, // GC right after archival: nothing is past the window
		{today + retention - 5*day, []string{"archived-earlier"}},
		{today + retention + day, []string{"by-experiment-uuid-1", "by-experiment-uuid-2", "by-resource-reference", "archived-individually"}},
	} {
		_, err := runStore.DeleteExpiredArchivedRuns(step.now-retention, 100)
		require.NoError(t, err)
		for _, id := range step.deletes {
			deletedSoFar[id] = true
		}
		for id := range runs {
			_, err := runStore.GetRun(id, false)
			assert.Equal(t, deletedSoFar[id], err != nil, "GC at day %+d after archival: %s deleted=%v", (step.now-today)/day, id, err != nil)
		}
	}
}

func TestListExperimentsLegacyStorageStateCursor(t *testing.T) {
	db, dialect := NewFakeDBOrFatal()
	defer db.Close()
	ids := []string{fakeID, fakeIDTwo, fakeIDThree}
	store, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(fakeID, nil), dialect)
	require.NoError(t, err)
	for _, id := range ids {
		store.uuid = util.NewFakeUUIDGeneratorOrFatal(id, nil)
		_, err = store.CreateExperiment(&model.Experiment{Name: id})
		require.NoError(t, err)
	}
	_, err = db.Exec("UPDATE experiments SET StorageState = ?", model.StorageStateAvailableV1)
	require.NoError(t, err)

	for _, direction := range []string{"asc", "desc"} {
		t.Run(direction, func(t *testing.T) {
			opts, err := list.NewOptions(&model.Experiment{}, 1, "storage_state "+direction, nil)
			require.NoError(t, err)
			var got []string
			for range ids {
				rows, total, token, err := store.ListExperiments(&model.FilterContext{}, opts)
				require.NoError(t, err)
				require.Equal(t, len(ids), total)
				require.Len(t, rows, 1)
				require.Equal(t, model.StorageStateAvailable, rows[0].StorageState)
				got = append(got, rows[0].UUID)
				if len(got) == len(ids) {
					require.Empty(t, token)
					break
				}
				require.NotEmpty(t, token)
				opts, err = list.NewOptionsFromToken(token, 1)
				require.NoError(t, err)
			}
			require.ElementsMatch(t, ids, got)
		})
	}
}

func TestArchiveExperiment_OrdersPatchedGenerations(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		archive, enable          int64
		enableFirst, wantEnabled bool
	}{
		{"older enable completes last", 4, 3, false, false},
		{"newer enable completes first", 4, 5, true, true},
		{"missing workflow fences late enable", DeletedScheduledWorkflowGeneration, 3, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, d, jobs := initializeDBAndStore()
			defer db.Close()
			experiments, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), nil, d)
			require.NoError(t, err)
			if tc.enableFirst {
				require.NoError(t, jobs.ChangeJobModeAtGeneration("1", true, tc.enable))
			}
			require.NoError(t, experiments.ArchiveExperiment(defaultFakeExpId, map[string]int64{"1": tc.archive}))
			if !tc.enableFirst {
				require.NoError(t, jobs.ChangeJobModeAtGeneration("1", true, tc.enable))
			}
			job, err := jobs.GetJob("1")
			require.NoError(t, err)
			require.Equal(t, tc.wantEnabled, job.Enabled)
			experiment, err := experiments.GetExperiment(defaultFakeExpId)
			require.NoError(t, err)
			require.Equal(t, model.StorageStateArchived, experiment.StorageState.ToV2())
		})
	}
}

func TestArchiveExperiment_ValidatesPatchedJobsAndRollsBack(t *testing.T) {
	db, d, jobs := initializeDBAndStore()
	defer db.Close()
	experiments, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), nil, d)
	require.NoError(t, err)

	// Job 1 belongs through ExperimentUUID. Job 2 is an older job whose only
	// link to this experiment is a resource reference.
	tx, err := db.Begin()
	require.NoError(t, err)
	require.NoError(t, NewResourceReferenceStore(db, nil, d).CreateResourceReferences(tx, []*model.ResourceReference{{
		ResourceUUID: "2", ResourceType: model.JobResourceType, ReferenceUUID: defaultFakeExpId, ReferenceName: "exp1", ReferenceType: model.ExperimentResourceType, Relationship: model.OwnerRelationship,
	}}))
	require.NoError(t, tx.Commit())
	// While the explicit owner is present, a stale reference cannot target
	// the other experiment's Kubernetes workload.
	page, err := jobs.ListJobsForExperimentArchive(defaultFakeExpId, "", 50)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Equal(t, "1", page[0].UUID)
	_, err = db.Exec("UPDATE jobs SET ExperimentUUID = '' WHERE UUID = '2'")
	require.NoError(t, err)
	first, err := jobs.ListJobsForExperimentArchive(defaultFakeExpId, "", 1)
	require.NoError(t, err)
	require.Len(t, first, 1)
	require.Equal(t, "1", first[0].UUID)
	second, err := jobs.ListJobsForExperimentArchive(defaultFakeExpId, first[0].UUID, 1)
	require.NoError(t, err)
	require.Len(t, second, 1)
	require.Equal(t, "2", second[0].UUID)
	require.Equal(t, "pp2", second[0].K8SName)
	require.Equal(t, "n1", second[0].Namespace)
	err = experiments.ArchiveExperiment(defaultFakeExpId, map[string]int64{"1": 4})
	require.True(t, util.IsUserErrorCodeMatch(err, codes.Aborted), "unexpected error: %v", err)

	_, err = db.Exec("CREATE TRIGGER fail_archive BEFORE UPDATE ON jobs WHEN OLD.UUID = '2' BEGIN SELECT RAISE(ABORT,'archive job failure'); END")
	require.NoError(t, err)
	generations := map[string]int64{"1": 4, "2": 7}
	require.ErrorContains(t, experiments.ArchiveExperiment(defaultFakeExpId, generations), "archive job failure")
	for _, id := range []string{"1", "2"} {
		job, err := jobs.GetJob(id)
		require.NoError(t, err)
		require.True(t, job.Enabled)
	}
	experiment, err := experiments.GetExperiment(defaultFakeExpId)
	require.NoError(t, err)
	require.Equal(t, model.StorageStateAvailable, experiment.StorageState.ToV2())
	var fences int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM recurring_run_report_states").Scan(&fences))
	require.Zero(t, fences)
	_, err = db.Exec("DROP TRIGGER fail_archive")
	require.NoError(t, err)
	require.NoError(t, experiments.ArchiveExperiment(defaultFakeExpId, generations))
	require.NoError(t, jobs.ChangeJobModeAtGeneration("2", true, 6))
	job, err := jobs.GetJob("2")
	require.NoError(t, err)
	require.False(t, job.Enabled)
}
