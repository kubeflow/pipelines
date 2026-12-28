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
	"fmt"
	"strings"
	"testing"

	"github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
)

func TestOwnershipSummariesPreservePointLookupSemantics(t *testing.T) {
	for _, driver := range []string{"mysql", "pgx"} {
		t.Run(driver, func(t *testing.T) {
			dbs, d := recurringIntegrationDatabases(t, driver)
			f := newProductionWriteFixture(t, dbs, d, "summary-run")
			a, _, err := f.write(0, "summary-artifact")
			require.NoError(t, err)
			tasks := NewTaskStore(dbs[0], util.NewFakeTimeForEpoch(), util.NewUUIDGenerator(), d)
			arts := f.store(1)
			varied := func(s string) []string { return []string{s, strings.ToUpper(s), s + " ", " " + s, s, "missing"} }
			batch := func(s string) []string {
				ids := []string{"", s}
				for n := 0; n < 2*maxIDsPerQuery+1; n++ {
					ids = append(ids, fmt.Sprintf("missing-%04d", n))
				}
				return append(ids, varied(s)...)
			}
			tm, err := tasks.GetTasksByIDs(batch(f.task.UUID))
			require.NoError(t, err)
			am, err := arts.GetArtifactsByIDs(batch(a.UUID))
			require.NoError(t, err)
			twant := make(map[string]*model.Task)
			awant := make(map[string]*model.Artifact)
			for _, k := range varied(f.task.UUID) {
				full, e := tasks.GetTask(k)
				if e != nil {
					require.True(t, util.IsUserErrorCodeMatch(e, codes.NotFound), "%v", e)
					continue
				}
				require.Len(t, full.OutputArtifactsHydrated, 1)
				require.Equal(t, a.UUID, full.OutputArtifactsHydrated[0].Value.UUID)
				twant[k] = &model.Task{UUID: full.UUID, Name: full.Name, Namespace: full.Namespace, RunUUID: full.RunUUID}
			}
			for _, k := range varied(a.UUID) {
				full, e := arts.GetArtifact(k)
				if e != nil {
					require.True(t, util.IsUserErrorCodeMatch(e, codes.NotFound), "%v", e)
					continue
				}
				awant[k] = &model.Artifact{UUID: full.UUID, Name: full.Name, Namespace: full.Namespace}
			}
			t.Logf("matching ownership keys: tasks %d vs %d, artifacts %d vs %d", len(tm), len(twant), len(am), len(awant))
			require.Equal(t, twant, tm)
			require.Equal(t, awant, am)
		})
	}
}

func TestOwnershipBatchSize(t *testing.T) {
	for _, driver := range []string{"mysql", "pgx", "sqlite"} {
		size := ownershipBatchSize(dialect.NewDBDialect(driver))
		if driver == "mysql" {
			require.LessOrEqual(t, size, 100)
		} else {
			require.Equal(t, 500, size)
		}
	}
}
