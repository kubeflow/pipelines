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

package mlmd

import (
	"bytes"
	"database/sql"
	"log"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTaskSwapLockDiagnostic(t *testing.T) {
	db := lifecycleTestDB(t)
	var evidence bytes.Buffer
	previous := log.Writer()
	defer log.SetOutput(previous)
	log.SetOutput(&evidence)

	// Sample fixed rows without racing other owners in Performance Schema.
	for _, tc := range []struct {
		owner                  sql.NullInt64
		lockType, status, want string
	}{
		{sql.NullInt64{Int64: 421, Valid: true}, "SHARED_READ", "GRANTED", "tasks (owner_thread_id=421, type=SHARED_READ, status=GRANTED)"},
		{sql.NullInt64{}, "EXCLUSIVE", "PENDING", "tasks (owner_thread_id=unknown, type=EXCLUSIVE, status=PENDING)"},
	} {
		evidence.Reset()
		var blocker sql.NullString
		err := db.Raw(`SELECT `+taskSwapLockDiagnostic+` FROM
			(SELECT 'tasks' AS OBJECT_NAME, ? AS OWNER_THREAD_ID, ? AS LOCK_TYPE, ? AS LOCK_STATUS)`,
			tc.owner, tc.lockType, tc.status).Row().Scan(&blocker)
		require.NoError(t, err)
		require.Equal(t, "tasks", logTaskSwapLock(blocker))
		require.Contains(t, evidence.String(), "MLMD task swap observed metadata lock on "+tc.want)
	}
}
