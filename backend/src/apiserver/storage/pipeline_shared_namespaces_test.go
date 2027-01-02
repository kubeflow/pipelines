// Copyright 2026 The Kubeflow Authors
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

	"github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/apiserver/list"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
)

// TestPipelineSharedNamespacesStore runs on SQLite and, in the backend CI
// database lanes, on MySQL and PostgreSQL. The list query mixes the namespace
// predicate's subquery with tag-filter subqueries, which exercises PostgreSQL's
// sequential $N placeholder numbering.
func TestPipelineSharedNamespacesStore(t *testing.T) {
	engines := map[string]func(t *testing.T) (*sql.DB, dialect.DBDialect){
		"sqlite": func(t *testing.T) (*sql.DB, dialect.DBDialect) {
			db, d := NewFakeDBOrFatal()
			t.Cleanup(func() { db.Close() })
			return db, d
		},
		"mysql": func(t *testing.T) (*sql.DB, dialect.DBDialect) {
			dbs, d := recurringIntegrationDatabases(t, "mysql")
			return dbs[0], d
		},
		"postgres": func(t *testing.T) (*sql.DB, dialect.DBDialect) {
			dbs, d := recurringIntegrationDatabases(t, "pgx")
			return dbs[0], d
		},
	}
	for name, open := range engines {
		t.Run(name, func(t *testing.T) {
			db, d := open(t)
			store := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewUUIDGenerator(), d)
			create := func(name, namespace string, tags map[string]string, shared ...string) *model.Pipeline {
				t.Helper()
				pipeline, err := store.CreatePipeline(&model.Pipeline{
					Name: name, Namespace: namespace, Status: model.PipelineReady,
					Tags: tags, SharedNamespaces: shared,
				})
				require.NoError(t, err)
				return pipeline
			}
			listIn := func(namespace string, tagFilters map[string]string) []string {
				t.Helper()
				opts, err := list.NewOptions(&model.Pipeline{}, 10, "name", nil)
				require.NoError(t, err)
				pipelines, total, _, err := store.ListPipelines(&model.FilterContext{
					ReferenceKey: &model.ReferenceKey{Type: model.NamespaceResourceType, ID: namespace},
				}, opts, &model.PipelineListOptions{TagFilters: tagFilters, IncludeSharedWithNamespace: true})
				require.NoError(t, err)
				names := make([]string, 0, len(pipelines))
				for _, pipeline := range pipelines {
					names = append(names, pipeline.Name)
				}
				assert.Equal(t, len(names), total, "total size counts the same rows")
				return names
			}

			shared := create("shared-training", "dev-ns", map[string]string{"team": "ml"}, "analytics", "prod")
			create("dev-only", "dev-ns", map[string]string{"team": "ml"})
			create("analytics-own", "analytics", map[string]string{"team": "bi"})
			create("global", "", nil)

			owned, total, _, err := store.ListPipelines(&model.FilterContext{ReferenceKey: &model.ReferenceKey{Type: model.NamespaceResourceType, ID: "analytics"}}, list.EmptyOptions(), nil)
			require.NoError(t, err)
			assert.Equal(t, 1, total)
			assert.Len(t, owned, 1)
			loaded, err := store.GetPipeline(shared.UUID)
			require.NoError(t, err)
			assert.Equal(t, []string{"analytics", "prod"}, loaded.SharedNamespaces)

			assert.Equal(t, []string{"dev-only", "shared-training"}, listIn("dev-ns", nil), "owner sees what it owns")
			assert.Equal(t, []string{"analytics-own", "shared-training"}, listIn("analytics", nil), "consumer sees its own and shared pipelines")
			assert.Equal(t, []string{"shared-training"}, listIn("analytics", map[string]string{"team": "ml"}), "tag filters compose with sharing")
			assert.Equal(t, []string{"global"}, listIn("", nil), "global listing is unchanged")
			assert.Empty(t, listIn("other", nil))

			require.NoError(t, store.UpdatePipelineFields(shared.UUID, PipelineUpdate{SharedNamespaces: []string{"prod"}}))
			assert.Equal(t, []string{"analytics-own"}, listIn("analytics", nil), "revoked consumers stop listing the pipeline")
			require.NoError(t, store.UpdatePipelineFields(shared.UUID, PipelineUpdate{SharedNamespaces: []string{}}))
			loaded, err = store.GetPipeline(shared.UUID)
			require.NoError(t, err)
			assert.Empty(t, loaded.SharedNamespaces)

			// The table has no foreign key, so deletion must remove consumer rows.
			require.NoError(t, store.UpdatePipelineFields(shared.UUID, PipelineUpdate{SharedNamespaces: []string{"prod"}}))
			require.NoError(t, store.DeletePipeline(shared.UUID))
			var remaining int
			require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM "+d.QuoteIdentifier(pipelineSharedNamespacesTable)).Scan(&remaining))
			assert.Zero(t, remaining, "deleting a pipeline removes its consumer rows")

			// The migration must not add a foreign key to pipelines: creating one
			// takes an exclusive metadata lock on pipelines during upgrades.
			foreignKeys := map[string]string{
				"sqlite":   `SELECT COUNT(*) FROM pragma_foreign_key_list('pipeline_shared_namespaces')`,
				"mysql":    `SELECT COUNT(*) FROM information_schema.REFERENTIAL_CONSTRAINTS WHERE CONSTRAINT_SCHEMA = DATABASE() AND TABLE_NAME = 'pipeline_shared_namespaces'`,
				"postgres": `SELECT COUNT(*) FROM information_schema.table_constraints WHERE table_schema = current_schema() AND table_name = 'pipeline_shared_namespaces' AND constraint_type = 'FOREIGN KEY'`,
			}
			var foreignKeyCount int
			require.NoError(t, db.QueryRow(foreignKeys[name]).Scan(&foreignKeyCount))
			assert.Zero(t, foreignKeyCount)
		})
	}
}

func TestPipelineSharingConcurrentWrites(t *testing.T) {
	for engine, driver := range map[string]string{"mysql": "mysql", "postgres": "pgx"} {
		t.Run(engine, func(t *testing.T) {
			dbs, d := recurringIntegrationDatabases(t, driver)
			store := func(i int) *PipelineStore {
				return NewPipelineStore(dbs[i], util.NewFakeTimeForEpoch(), util.NewUUIDGenerator(), d)
			}
			p, err := store(0).CreatePipeline(&model.Pipeline{Name: "training", Namespace: "owner", Status: model.PipelineReady})
			require.NoError(t, err)
			replace := func(i int, grants []string) error {
				return store(i).UpdatePipelineFields(p.UUID, PipelineUpdate{SharedNamespaces: grants})
			}
			for round := 0; round < 5; round++ {
				start := make(chan struct{})
				results := make(chan error, 3)
				for i, grants := range [][]string{{"alpha"}, {"beta"}, {}} {
					go func() { <-start; results <- replace(i, grants) }()
				}
				close(start)
				for range 3 {
					assert.NoError(t, <-results)
				}
				grants, err := store(0).GetPipelineSharedNamespaces(p.UUID)
				require.NoError(t, err)
				assert.LessOrEqual(t, len(grants), 1)
			}
			require.NoError(t, replace(0, []string{"alpha"}))
			result := make(chan error, 1)
			go func() { result <- replace(1, []string{"beta"}) }()
			require.NoError(t, store(0).DeletePipelineAndVersions(p.UUID))
			if err := <-result; err != nil {
				assert.True(t, util.IsUserErrorCodeMatch(err, codes.NotFound), err)
			}
			assert.Error(t, replace(0, []string{"orphan"}))
			grants, err := store(0).GetPipelineSharedNamespaces(p.UUID)
			require.NoError(t, err)
			assert.Empty(t, grants)
		})
	}
}

func TestSharingReusedPipelineID(t *testing.T) {
	for _, withVersion := range []bool{false, true} {
		db, d := NewFakeDBOrFatal()
		t.Cleanup(func() { db.Close() })
		store := NewPipelineStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(DefaultFakePipelineId, nil), d)
		_, err := db.Exec("INSERT INTO pipeline_shared_namespaces (PipelineId, Namespace) VALUES (?, 'stale')", DefaultFakePipelineId)
		require.NoError(t, err)
		p := &model.Pipeline{Name: "new", Namespace: "owner", Status: model.PipelineReady}
		if withVersion {
			p.SharedNamespaces = []string{"current"}
			_, _, err = store.CreatePipelineAndPipelineVersion(p, &model.PipelineVersion{Name: "v1", Status: model.PipelineVersionReady})
		} else {
			_, err = store.CreatePipeline(p)
		}
		require.NoError(t, err)
		grants, err := store.GetPipelineSharedNamespaces(DefaultFakePipelineId)
		require.NoError(t, err)
		assert.Equal(t, p.SharedNamespaces, grants)
	}
}
