// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package clientmanager

import (
	"context"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/v2/objectstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInitBlobObjectStore_LocalRootNeedsNoObjectStoreServer(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "artifacts")
	// The S3 settings are left unset: a configured local root must not
	// require or contact an object store server.
	setConfig(t, map[string]interface{}{
		objectStoreLocalRoot:           root,
		"ObjectStoreConfig.Host":       "",
		"ObjectStoreConfig.BucketName": "",
	})
	t.Cleanup(func() {
		_, err := objectstore.SetLocalRoot("")
		require.NoError(t, err)
	})

	store, err := initBlobObjectStore(ctx, time.Second)
	require.NoError(t, err)
	require.NoError(t, store.AddFile(ctx, []byte("pipeline spec"), "pipelines/pipeline-1"))

	// A second initialization stands in for an API server restart.
	restarted, err := initBlobObjectStore(ctx, time.Second)
	require.NoError(t, err)
	reader, err := restarted.GetFileReader(ctx, "pipelines/pipeline-1")
	require.NoError(t, err)
	defer reader.Close()
	content, err := io.ReadAll(reader)
	require.NoError(t, err)
	assert.Equal(t, "pipeline spec", string(content))

	// The same root is now accepted for file:// pipeline roots.
	_, err = objectstore.ParseBucketPathToConfig("file://" + filepath.ToSlash(root) + "/v2/artifacts")
	require.NoError(t, err)
}

func TestInitBlobObjectStore_RejectsRelativeLocalRoot(t *testing.T) {
	setConfig(t, map[string]interface{}{objectStoreLocalRoot: "relative/artifacts"})

	_, err := initBlobObjectStore(context.Background(), time.Second)
	require.ErrorContains(t, err, "ObjectStoreConfig.LocalRoot is invalid")
}

func TestValidateKFPRuntimeOptions(t *testing.T) {
	require.NoError(t, validateKFPRuntimeOptions(&Options{UsePipelineKubernetesStorage: true}),
		"Argo deployments are not restricted")

	setConfig(t, map[string]interface{}{common.RuntimeEngine: common.RuntimeEngineKFP, common.RuntimeExecutor: "docker", common.MultiUserMode: false})
	require.NoError(t, validateKFPRuntimeOptions(&Options{}))
	require.ErrorContains(t, validateKFPRuntimeOptions(&Options{UsePipelineKubernetesStorage: true}), "cannot store pipelines in Kubernetes")
	require.ErrorContains(t, validateKFPRuntimeOptions(&Options{GlobalKubernetesWebhookMode: true}), "cannot store pipelines in Kubernetes")

	setConfig(t, map[string]interface{}{common.MultiUserMode: true})
	require.ErrorContains(t, validateKFPRuntimeOptions(&Options{}), "does not support multi-user mode")
}
