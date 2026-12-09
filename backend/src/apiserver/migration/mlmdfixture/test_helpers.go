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

package mlmdfixture

import (
	"database/sql"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pb "github.com/kubeflow/pipelines/third_party/ml-metadata/go/ml_metadata"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// RestoreReleasedKFPDatabase replays the KFP section of the release dump on one session.
func RestoreReleasedKFPDatabase(t testing.TB, db *sql.DB, dump string) {
	t.Helper()
	prelude, remainder, found := strings.Cut(dump, "CREATE DATABASE /*!32312 IF NOT EXISTS*/ `mlpipeline`")
	require.True(t, found, "the released dump must contain the KFP schema")
	_, source, found := strings.Cut(remainder, "USE `mlpipeline`;")
	require.True(t, found)
	source, remainder, found = strings.Cut(source, "CREATE DATABASE /*!32312 IF NOT EXISTS*/ `metadb`")
	require.True(t, found, "the released dump must contain the matching MLMD schema")
	const footerStart = "/*!40103 SET TIME_ZONE=@OLD_TIME_ZONE */;"
	_, footer, found := strings.Cut(remainder, footerStart)
	require.True(t, found, "the released dump must restore session settings")
	conn, err := db.Conn(t.Context())
	require.NoError(t, err)
	defer conn.Close()
	const settingsQuery = "SELECT @@SESSION.foreign_key_checks, @@SESSION.sql_mode"
	var foreignKeys, restoredForeignKeys int
	var sqlMode, restoredSQLMode string
	require.NoError(t, conn.QueryRowContext(t.Context(), settingsQuery).Scan(&foreignKeys, &sqlMode))
	_, err = conn.ExecContext(t.Context(), prelude+source+footerStart+footer)
	require.NoError(t, err, "replay released KFP schema and records")
	require.NoError(t, conn.QueryRowContext(t.Context(), settingsQuery).Scan(&restoredForeignKeys, &restoredSQLMode))
	require.Equal(t, foreignKeys, restoredForeignKeys)
	require.Equal(t, sqlMode, restoredSQLMode)
}

// ServeKubernetes starts an HTTP fixture with the caller's scenario-specific responses
// and returns the path to a kubeconfig for subprocesses.
func ServeKubernetes(t testing.TB, handler http.HandlerFunc) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	path := filepath.Join(t.TempDir(), "kubeconfig")
	config := "apiVersion: v1\nkind: Config\nclusters:\n- name: test\n  cluster:\n    server: " + server.URL +
		"\ncontexts:\n- name: test\n  context:\n    cluster: test\n    user: test\ncurrent-context: test\nusers:\n- name: test\n  user: {}\n"
	require.NoError(t, os.WriteFile(path, []byte(config), 0600))
	return path
}

// ServeMLMD starts a loopback gRPC fixture and returns its endpoint.
func ServeMLMD(t testing.TB, source pb.MetadataStoreServiceServer) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer()
	pb.RegisterMetadataStoreServiceServer(server, source)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { server.Stop(); _ = listener.Close() })
	return listener.Addr().String()
}
