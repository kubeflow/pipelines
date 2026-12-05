// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package component

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/kubeflow/pipelines/backend/src/v2/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gocloud.dev/blob"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
)

func TestResolveArtifactBucketConfig_UsesPathLookupForDefaultMinioRoot(t *testing.T) {
	ctx := context.Background()
	clientSet := fake.NewSimpleClientset(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kfp-launcher",
			Namespace: "kubeflow",
		},
		Data: map[string]string{
			"defaultPipelineRoot": "minio://mlpipeline/v2/artifacts",
		},
	})

	launcherConfig, err := config.FetchLauncherConfigMap(ctx, clientSet, "kubeflow")
	require.NoError(t, err)

	bucketConfig, sessionLookupPath, isTrustedQuery, err := resolveArtifactBucketConfig(
		launcherConfig,
		"minio://mlpipeline/v2/artifacts/run-1/system-container/executor-logs",
	)
	require.NoError(t, err)
	assert.True(t, isTrustedQuery)
	require.Equal(
		t,
		"minio://mlpipeline/v2/artifacts/run-1/system-container/executor-logs",
		sessionLookupPath,
	)
	assert.Equal(
		t,
		"minio://mlpipeline?prefix=v2/artifacts/run-1/system-container/executor-logs/",
		bucketConfig.BucketURL(),
	)

	sessionInfo, err := launcherConfig.GetStoreSessionInfo(sessionLookupPath, isTrustedQuery)
	require.NoError(t, err)
	assert.Equal(t, "minio", sessionInfo.Provider)
	assert.Equal(t, "false", sessionInfo.Params["fromEnv"])
	assert.Equal(t, "minio", sessionInfo.Params["region"])
}

func TestResolveArtifactBucketConfig_PreservesExplicitProviderQueryString(t *testing.T) {
	ctx := context.Background()
	clientSet := fake.NewSimpleClientset(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kfp-launcher",
			Namespace: "kubeflow",
		},
		Data: map[string]string{
			"defaultPipelineRoot": "minio://mlpipeline/v2/artifacts?endpoint=seaweedfs.kubeflow:9000&region=minio&disableSSL=true",
		},
	})

	launcherConfig, err := config.FetchLauncherConfigMap(ctx, clientSet, "kubeflow")
	require.NoError(t, err)

	_, sessionLookupPath, isTrustedQuery, err := resolveArtifactBucketConfig(
		launcherConfig,
		"minio://mlpipeline/v2/artifacts/run-1/system-container/executor-logs",
	)
	require.NoError(t, err)
	assert.True(t, isTrustedQuery)
	assert.Equal(
		t,
		"minio://mlpipeline/v2/artifacts/run-1/system-container/executor-logs?endpoint=seaweedfs.kubeflow:9000&region=minio&disableSSL=true",
		sessionLookupPath,
	)
	assert.NotContains(t, sessionLookupPath, "prefix=")

	sessionInfo, err := launcherConfig.GetStoreSessionInfo(sessionLookupPath, isTrustedQuery)
	require.NoError(t, err)
	assert.Equal(t, "minio", sessionInfo.Provider)
	assert.Equal(t, "true", sessionInfo.Params["fromEnv"])
	assert.Equal(t, "seaweedfs.kubeflow:9000", sessionInfo.Params["endpoint"])
	assert.Equal(t, "true", sessionInfo.Params["disableSSL"])
}

func TestResolveArtifactBucketConfig_NilConfigRejectsOutsideRootURI(t *testing.T) {
	_, _, _, err := resolveArtifactBucketConfig(
		nil,
		"s3://other-bucket/outside/path",
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "outside the configured pipeline root")
}

func TestResolveArtifactBucketConfig_NilConfigAllowsUnderDefaultRoot(t *testing.T) {
	bucketConfig, sessionLookupPath, _, err := resolveArtifactBucketConfig(
		nil,
		"minio://mlpipeline/v2/artifacts/run-1/system-container/executor-logs",
	)
	require.NoError(t, err)
	assert.Equal(
		t,
		"minio://mlpipeline/v2/artifacts/run-1/system-container/executor-logs",
		sessionLookupPath,
	)
	assert.NotNil(t, bucketConfig)
}

func TestObjectStoreClientGetBucket_RejectsEncodedQueryDelimiterBypass(t *testing.T) {
	ctx := context.Background()
	clientSet := fake.NewSimpleClientset(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kfp-launcher",
			Namespace: "kubeflow",
		},
		Data: map[string]string{
			"defaultPipelineRoot": "s3://bucket/allowed/path",
		},
	})

	launcherConfig, err := config.FetchLauncherConfigMap(ctx, clientSet, "kubeflow")
	require.NoError(t, err)

	objectStoreClient := NewObjectStoreClient(&fakeObjectStoreDependencies{
		launcherConfig:    launcherConfig,
		k8sClient:         clientSet,
		namespace:         "kubeflow",
		openedBucketCache: map[string]*blob.Bucket{},
	})

	_, _, err = objectStoreClient.getBucket(
		ctx,
		"model",
		"s3://bucket/other/%3Fendpoint=attacker.example:9000%26disableSSL=true/file",
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "encoded query delimiters")
}

func TestObjectStoreClientGetBucket_AdminConfigWinsAndReusesCachedBucket(t *testing.T) {
	ctx := context.Background()
	clientSet := fake.NewSimpleClientset(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kfp-launcher",
			Namespace: "kubeflow",
		},
		Data: map[string]string{
			"defaultPipelineRoot": "s3://root-bucket/pipelines?endpoint=https%3A%2F%2F10.0.0.1%3A9000",
			"providers": `
s3:
  default:
    endpoint: s3.company.example
    region: us-east-1
    credentials:
      fromEnv: true
`,
		},
	})

	launcherConfig, err := config.FetchLauncherConfigMap(ctx, clientSet, "kubeflow")
	require.NoError(t, err)

	cache := map[string]*blob.Bucket{}
	objectStoreClient := NewObjectStoreClient(&fakeObjectStoreDependencies{
		launcherConfig:    launcherConfig,
		k8sClient:         clientSet,
		namespace:         "kubeflow",
		openedBucketCache: cache,
	})

	bucket1, base1, err := objectStoreClient.getBucket(
		ctx,
		"model",
		"s3://root-bucket/pipelines/run-1/file.txt?endpoint=attacker.example&disableSSL=true",
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, bucket1.Close())
	})
	assert.Equal(t, "file.txt", base1)

	var client *s3.Client
	require.True(t, bucket1.As(&client))
	require.NotNil(t, client.Options().BaseEndpoint)
	assert.Equal(t, "https://s3.company.example", aws.ToString(client.Options().BaseEndpoint))
	assert.False(t, client.Options().EndpointOptions.DisableHTTPS)

	bucket2, base2, err := objectStoreClient.getBucket(
		ctx,
		"model",
		"s3://root-bucket/pipelines/run-1/other.txt?endpoint=attacker.example&disableSSL=true",
	)
	require.NoError(t, err)
	assert.Equal(t, "other.txt", base2)
	assert.Same(t, bucket1, bucket2)
	assert.Len(t, cache, 1)
}

type fakeObjectStoreDependencies struct {
	launcherConfig    *config.Config
	k8sClient         kubernetes.Interface
	namespace         string
	openedBucketCache map[string]*blob.Bucket
}

func (f *fakeObjectStoreDependencies) GetOpenedBucketCache() map[string]*blob.Bucket {
	return f.openedBucketCache
}

func (f *fakeObjectStoreDependencies) SetOpenedBucket(key string, bucket *blob.Bucket) {
	f.openedBucketCache[key] = bucket
}

func (f *fakeObjectStoreDependencies) GetLauncherConfig() *config.Config {
	return f.launcherConfig
}

func (f *fakeObjectStoreDependencies) GetK8sClient() kubernetes.Interface {
	return f.k8sClient
}

func (f *fakeObjectStoreDependencies) GetNamespace() string {
	return f.namespace
}
