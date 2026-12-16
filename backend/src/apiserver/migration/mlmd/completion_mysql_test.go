// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package mlmd_test

import (
	"context"
	"testing"
	"time"

	"github.com/kubeflow/pipelines/backend/src/apiserver/migration/mlmd"
	"github.com/stretchr/testify/require"
)

func TestMySQLCleanupRevalidatesRecordedHistory(t *testing.T) {
	for _, tc := range []struct {
		name              string
		change            string
		recoverWithSource bool
	}{
		{name: "intact"},
		{name: "missing link", change: "DELETE FROM artifact_tasks ORDER BY UUID LIMIT 1", recoverWithSource: true},
		{name: "changed link", change: "UPDATE artifact_tasks SET ArtifactKey='changed' ORDER BY UUID LIMIT 1"},
		{name: "changed cache producer", change: "UPDATE tasks SET CachedTaskUUID=NULL WHERE CachedTaskUUID IS NOT NULL ORDER BY UUID LIMIT 1"},
		{name: "legacy marker", change: "DROP TABLE mlmd_migration_complete; CREATE TABLE mlmd_migration_complete (ID tinyint NOT NULL PRIMARY KEY) ENGINE=InnoDB; INSERT INTO mlmd_migration_complete (ID) VALUES (1)", recoverWithSource: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, _, _, _ := scratchMySQLDatabase(t)
			fixture := readMigrationFixture(t)
			loadPinnedReleaseDatabase(t, db, fixture)
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()

			_, err := db.Exec("CREATE TABLE released_tasks LIKE tasks")
			require.NoError(t, err)
			_, err = db.Exec("INSERT INTO released_tasks SELECT * FROM tasks")
			require.NoError(t, err)
			source := pinnedReleaseClient(t, fixture)
			validated, err := mlmd.Migrate(ctx, source, db, fixtureMigrationOptions)
			require.NoError(t, err)
			require.Equal(t, fixture.Assertions.Counts.Target["artifact_tasks"], validated.Links)
			expected := readNativeRows(t, db)

			_, err = db.Exec("RENAME TABLE released_tasks TO tasks_pre_migration")
			require.NoError(t, err)
			_, err = db.Exec("DELETE FROM mlmd_migration_complete WHERE ID=1")
			require.NoError(t, err)
			holder, err := db.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer holder.Rollback()
			var taskID string
			require.NoError(t, holder.QueryRowContext(ctx, "SELECT UUID FROM tasks_pre_migration LIMIT 1").Scan(&taskID))
			_, err = mlmd.Migrate(ctx, source, db, fixtureMigrationOptions)
			require.ErrorContains(t, err, "MySQL lock wait expired during MLMD migration")
			require.NoError(t, holder.Rollback())
			state, err := mlmd.ClassifyStartup(ctx, db, "mysql")
			require.NoError(t, err)
			require.Equal(t, mlmd.CleanupPending, state)

			if tc.change != "" {
				result, err := db.Exec(tc.change)
				require.NoError(t, err)
				changed, err := result.RowsAffected()
				require.NoError(t, err)
				require.EqualValues(t, 1, changed)
			}

			report, err := mlmd.Migrate(ctx, nil, db, mlmd.MigrationOptions{DestinationModeUnspecified: true})
			if tc.change == "" {
				require.NoError(t, err)
				require.Equal(t, validated.Links, report.Links)
			} else {
				require.ErrorContains(t, err, "cleanup evidence")
				state, err := mlmd.ClassifyStartup(ctx, db, "mysql")
				require.NoError(t, err)
				require.Equal(t, mlmd.CleanupPending, state, "keep the backup available for recovery")
				if !tc.recoverWithSource {
					_, err = mlmd.Migrate(ctx, source, db, fixtureMigrationOptions)
					require.ErrorContains(t, err, "conflicting migrated fields")
					state, err = mlmd.ClassifyStartup(ctx, db, "mysql")
					require.NoError(t, err)
					require.Equal(t, mlmd.CleanupPending, state)
					return
				}
				report, err = mlmd.Migrate(ctx, source, db, fixtureMigrationOptions)
				require.NoError(t, err)
				require.Equal(t, validated.Links, report.Links)
			}

			state, err = mlmd.ClassifyStartup(ctx, db, "mysql")
			require.NoError(t, err)
			require.Equal(t, mlmd.Native, state)
			require.Equal(t, expected, readNativeRows(t, db))
		})
	}
}
