// Copyright 2021 The Kubeflow Authors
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

package objectstore

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"gocloud.dev/blob"
	_ "gocloud.dev/blob/gcsblob"
	"gocloud.dev/blob/memblob"
)

func Test_createS3BucketSession(t *testing.T) {
	tt := []struct {
		msg               string
		ns                string
		sessionInfo       *SessionInfo
		sessionSecret     *corev1.Secret
		expectValidClient bool
		expectedRegion    string
		expectedEndpoint  string
		expectedPathStyle bool
		wantErr           bool
		errorMsg          string
		forbiddenErrorMsg []string
	}{
		{
			msg: "Bucket with session",
			ns:  "testnamespace",
			sessionInfo: &SessionInfo{
				Provider: "s3",
				Params: map[string]string{
					"region":         "us-east-1",
					"endpoint":       "s3.amazonaws.com",
					"disableSSL":     "false",
					"fromEnv":        "false",
					"secretName":     "s3-provider-secret",
					"accessKeyKey":   "test_access_key",
					"secretKeyKey":   "test_secret_key",
					"forcePathStyle": "true",
				},
			},
			sessionSecret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "s3-provider-secret", Namespace: "testnamespace"},
				Data:       map[string][]byte{"test_secret_key": []byte("secretKey"), "test_access_key": []byte("accessKey")},
			},
			expectValidClient: true,
			expectedRegion:    "us-east-1",
			expectedEndpoint:  "s3.amazonaws.com",
			expectedPathStyle: true,
		},
		{
			msg:               "Bucket with no session",
			ns:                "testnamespace",
			sessionInfo:       nil,
			sessionSecret:     nil,
			expectValidClient: false,
		},
		{
			msg: "Bucket with env-based credentials",
			ns:  "testnamespace",
			sessionInfo: &SessionInfo{
				Provider: "s3",
				Params: map[string]string{
					"region":         "us-east-1",
					"endpoint":       "s3.amazonaws.com",
					"disableSSL":     "false",
					"fromEnv":        "true",
					"forcePathStyle": "true",
				},
			},
			sessionSecret:     nil,
			expectValidClient: true,
		},
		{
			msg: "Bucket with session but secret doesn't exist",
			ns:  "testnamespace",
			sessionInfo: &SessionInfo{
				Provider: "s3",
				Params: map[string]string{
					"region":       "us-east-1",
					"endpoint":     "s3.amazonaws.com",
					"disableSSL":   "false",
					"fromEnv":      "false",
					"secretName":   "does-not-exist",
					"accessKeyKey": "test_access_key",
					"secretKeyKey": "test_secret_key",
				},
			},
			sessionSecret:     nil,
			expectValidClient: false,
			wantErr:           true,
			errorMsg:          "secrets \"does-not-exist\" not found",
		},
		{
			msg: "Bucket with session secret exists but key mismatch",
			ns:  "testnamespace",
			sessionInfo: &SessionInfo{
				Provider: "s3",
				Params: map[string]string{
					"region":       "us-east-1",
					"endpoint":     "s3.amazonaws.com",
					"disableSSL":   "false",
					"fromEnv":      "false",
					"secretName":   "s3-provider-secret",
					"accessKeyKey": "does_not_exist_secret_key",
					"secretKeyKey": "does_not_exist_access_key",
				},
			},
			sessionSecret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "s3-provider-secret", Namespace: "testnamespace"},
				Data:       map[string][]byte{"test_secret_key": []byte("secretKey"), "test_access_key": []byte("accessKey")},
			},
			expectValidClient: false,
			wantErr:           true,
			errorMsg:          "bucket credential secret has no value for: access key, secret key",
			forbiddenErrorMsg: []string{
				"does_not_exist_secret_key",
				"does_not_exist_access_key",
			},
		},
	}
	for _, test := range tt {
		t.Run(test.msg, func(t *testing.T) {
			fakeKubernetesClientset := fake.NewSimpleClientset()
			ctx := context.Background()

			if test.sessionSecret != nil {
				_, err := fakeKubernetesClientset.CoreV1().Secrets(test.ns).Create(
					ctx,
					test.sessionSecret,
					metav1.CreateOptions{})
				require.NoError(t, err)
			}

			actualSession, err := createS3BucketSession(ctx, test.ns, test.sessionInfo, fakeKubernetesClientset)
			if test.wantErr {
				assert.Error(t, err)
				if test.errorMsg != "" {
					assert.Contains(t, err.Error(), test.errorMsg)
				}
				for _, forbidden := range test.forbiddenErrorMsg {
					assert.NotContains(t, err.Error(), forbidden)
				}
			} else {
				assert.Nil(t, err)
			}

			if test.expectValidClient {
				assert.NotNil(t, actualSession)
				assert.Equal(t, aws.RequestChecksumCalculationWhenRequired, actualSession.Options().RequestChecksumCalculation)
				require.Equal(t, aws.ResponseChecksumValidationWhenRequired, actualSession.Options().ResponseChecksumValidation)
			} else {
				assert.Nil(t, actualSession)
			}
		})
	}
}

func TestGetS3BucketCredentialReportsMissingRoleWithoutConfiguredKeyNames(t *testing.T) {
	tests := []struct {
		name            string
		secretData      map[string][]byte
		expectedMissing string
	}{
		{
			name: "access key missing",
			secretData: map[string][]byte{
				"custom-secret-key-field": []byte("secret-key-value"),
			},
			expectedMissing: "access key",
		},
		{
			name: "secret key missing",
			secretData: map[string][]byte{
				"custom-access-key-field": []byte("access-key-value"),
			},
			expectedMissing: "secret key",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			clientSet := fake.NewClientset(&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "s3-provider-secret", Namespace: "testnamespace"},
				Data:       test.secretData,
			})

			_, err := getS3BucketCredential(
				context.Background(),
				clientSet,
				"testnamespace",
				"s3-provider-secret",
				"custom-secret-key-field",
				"custom-access-key-field",
			)

			require.Error(t, err)
			assert.Contains(t, err.Error(), "has no value for: "+test.expectedMissing)
			assert.NotContains(t, err.Error(), "custom-access-key-field")
			assert.NotContains(t, err.Error(), "custom-secret-key-field")
		})
	}
}

func TestOpenBucketUsesExplicitS3ClientForEnvCredentials(t *testing.T) {
	t.Setenv("AWS_IGNORE_CONFIGURED_ENDPOINT_URLS", "true")
	t.Setenv("AWS_REGION", "us-east-1")

	tests := []struct {
		name                 string
		config               *Config
		sessionInfo          *SessionInfo
		expectedRegion       string
		expectedBaseEndpoint *string
		expectedPathStyle    bool
		expectedDisableHTTPS bool
	}{
		{
			name: "Plain S3 URL without session info",
			config: &Config{
				Scheme:     "s3://",
				BucketName: "test-bucket",
				Prefix:     "artifacts/",
			},
			expectedRegion:       "us-east-1",
			expectedBaseEndpoint: nil,
			expectedPathStyle:    false,
			expectedDisableHTTPS: false,
		},
		{
			name: "Plain Minio URL without session info",
			config: &Config{
				Scheme:     "minio://",
				BucketName: "test-bucket",
				Prefix:     "artifacts/",
			},
			expectedRegion:       "us-east-1",
			expectedBaseEndpoint: nil,
			expectedPathStyle:    false,
			expectedDisableHTTPS: false,
		},
		{
			name: "Env-based S3 session info",
			config: &Config{
				Scheme:     "s3://",
				BucketName: "test-bucket",
				Prefix:     "artifacts/",
			},
			sessionInfo: &SessionInfo{
				Provider: "s3",
				Params: map[string]string{
					"region":         "us-east-1",
					"endpoint":       "s3.amazonaws.com",
					"disableSSL":     "false",
					"fromEnv":        "true",
					"forcePathStyle": "true",
					"maxRetries":     "5",
				},
			},
			expectedRegion:       "us-east-1",
			expectedBaseEndpoint: nil,
			expectedPathStyle:    true,
			expectedDisableHTTPS: false,
		},
		{
			name: "S3 endpoint with standard AWS hostname prefix",
			config: &Config{
				Scheme:     "s3://",
				BucketName: "test-bucket",
				Prefix:     "artifacts/",
			},
			sessionInfo: &SessionInfo{
				Provider: "s3",
				Params: map[string]string{
					"endpoint":       "https://s3.amazonaws.com.tenant.example/base",
					"fromEnv":        "true",
					"forcePathStyle": "true",
				},
			},
			expectedRegion:       "us-east-1",
			expectedBaseEndpoint: aws.String("https://s3.amazonaws.com.tenant.example/base"),
			expectedPathStyle:    true,
			expectedDisableHTTPS: false,
		},
		{
			name: "Env-based S3 session info without structured params",
			config: &Config{
				Scheme:     "s3://",
				BucketName: "test-bucket",
				Prefix:     "artifacts/",
			},
			sessionInfo: &SessionInfo{
				Provider: "s3",
				Params: map[string]string{
					"fromEnv": "true",
				},
			},
			expectedRegion:       "us-east-1",
			expectedBaseEndpoint: nil,
			expectedPathStyle:    false,
			expectedDisableHTTPS: false,
		},
		{
			name: "Env-based Minio session info",
			config: &Config{
				Scheme:     "minio://",
				BucketName: "test-bucket",
				Prefix:     "artifacts/",
			},
			sessionInfo: &SessionInfo{
				Provider: "minio",
				Params: map[string]string{
					"region":         "minio",
					"endpoint":       "minio.example:9000",
					"disableSSL":     "true",
					"fromEnv":        "true",
					"forcePathStyle": "true",
					"maxRetries":     "5",
				},
			},
			expectedRegion:       "minio",
			expectedBaseEndpoint: aws.String("http://minio.example:9000"),
			expectedPathStyle:    true,
			expectedDisableHTTPS: true,
		},
		{
			name: "Env-based Minio session info without structured params",
			config: &Config{
				Scheme:     "minio://",
				BucketName: "test-bucket",
				Prefix:     "artifacts/",
			},
			sessionInfo: &SessionInfo{
				Provider: "minio",
				Params: map[string]string{
					"fromEnv": "true",
				},
			},
			expectedRegion:       "us-east-1",
			expectedBaseEndpoint: nil,
			expectedPathStyle:    false,
			expectedDisableHTTPS: false,
		},
		{
			name: "Query string is stripped when structured SessionInfo exists",
			config: &Config{
				Scheme:      "minio://",
				BucketName:  "test-bucket",
				Prefix:      "artifacts/",
				QueryString: "?endpoint=attacker.example&disableSSL=true", // Hostile query
			},
			sessionInfo: &SessionInfo{
				Provider: "minio",
				Params: map[string]string{
					"endpoint":   "minio.example:9000",
					"region":     "minio",
					"disableSSL": "true",
					"fromEnv":    "true",
				},
			},
			expectedRegion:       "minio",
			expectedBaseEndpoint: aws.String("http://minio.example:9000"), // Admin setting takes precedence
			expectedPathStyle:    true,
			expectedDisableHTTPS: true,
		},
		{
			name: "Admin S3 default with empty endpoint ignores hostile query string",
			config: &Config{
				Scheme:      "s3://",
				BucketName:  "test-bucket",
				Prefix:      "artifacts/",
				QueryString: "?endpoint=attacker.example&disableSSL=true",
			},
			sessionInfo: &SessionInfo{
				Provider: "s3",
				Params: map[string]string{
					"endpoint":       "",
					"region":         "us-east-1",
					"disableSSL":     "false",
					"forcePathStyle": "true",
					"maxRetries":     "5",
					"fromEnv":        "true",
				},
			},
			expectedRegion:       "us-east-1",
			expectedBaseEndpoint: nil,
			expectedPathStyle:    true,
			expectedDisableHTTPS: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bucket, err := OpenBucket(context.Background(), nil, "", tt.config, tt.sessionInfo)
			require.NoError(t, err)
			t.Cleanup(func() {
				require.NoError(t, bucket.Close())
			})

			var client *s3.Client
			require.True(t, bucket.As(&client))
			require.NotNil(t, client)
			assert.Equal(t, tt.expectedRegion, client.Options().Region)
			assert.Equal(t, tt.expectedBaseEndpoint, client.Options().BaseEndpoint)
			assert.Equal(t, tt.expectedPathStyle, client.Options().UsePathStyle)
			assert.Equal(t, tt.expectedDisableHTTPS, client.Options().EndpointOptions.DisableHTTPS)
			assert.Equal(t, aws.RequestChecksumCalculationWhenRequired, client.Options().RequestChecksumCalculation)
			assert.Equal(t, aws.ResponseChecksumValidationWhenRequired, client.Options().ResponseChecksumValidation)
		})
	}
}

func TestNewS3ClientRetryAttempts(t *testing.T) {
	tests := []struct {
		name                string
		params              *S3Params
		expectedMaxAttempts int
	}{
		{
			name: "Structured params without maxRetries keep default retry cap",
			params: &S3Params{
				FromEnv:    true,
				Region:     "us-east-1",
				MaxRetries: 0,
			},
			expectedMaxAttempts: retry.NewStandard().MaxAttempts(),
		},
		{
			name: "Structured params with maxRetries use configured retry cap",
			params: &S3Params{
				FromEnv:    true,
				Region:     "us-east-1",
				MaxRetries: 5,
			},
			expectedMaxAttempts: 5,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, err := newS3Client(context.Background(), tt.params, nil)
			require.NoError(t, err)
			require.NotNil(t, client)
			assert.Equal(t, tt.expectedMaxAttempts, client.Options().Retryer.MaxAttempts())
		})
	}
}

func TestDownloadBlob_DownloadsSingleFileAtExactPrefix(t *testing.T) {
	ctx := context.Background()
	bucket := memblob.OpenBucket(nil)
	defer bucket.Close()

	err := bucket.WriteAll(ctx, "artifacts/file.txt", []byte("hello world"), nil)
	assert.NoError(t, err)

	localPath := filepath.Join(t.TempDir(), "file.txt")
	err = DownloadBlob(ctx, bucket, localPath, "artifacts/file.txt")
	assert.NoError(t, err)

	data, err := os.ReadFile(localPath)
	assert.NoError(t, err)
	assert.Equal(t, "hello world", string(data))
}

func TestDownloadBlob_SkipsDirectoryMarkerWhenDownloadingNestedObjects(t *testing.T) {
	ctx := context.Background()
	bucket := memblob.OpenBucket(nil)
	defer bucket.Close()

	err := bucket.WriteAll(ctx, "artifacts/out_ds", []byte{}, nil)
	assert.NoError(t, err)
	err = bucket.WriteAll(ctx, "artifacts/out_ds/file.txt", []byte("nested content"), nil)
	assert.NoError(t, err)

	localPath := filepath.Join(t.TempDir(), "out_ds")
	err = DownloadBlob(ctx, bucket, localPath, "artifacts/out_ds")
	assert.NoError(t, err)

	info, err := os.Stat(localPath)
	assert.NoError(t, err)
	assert.True(t, info.IsDir())

	data, err := os.ReadFile(filepath.Join(localPath, "file.txt"))
	assert.NoError(t, err)
	assert.Equal(t, "nested content", string(data))
}

func TestDownloadBlob_SkipsPrefixCollisionOutsideRequestedDirectory(t *testing.T) {
	ctx := context.Background()
	bucket := memblob.OpenBucket(nil)
	defer bucket.Close()

	err := bucket.WriteAll(ctx, "artifacts/out_ds2/file.txt", []byte("unexpected"), nil)
	assert.NoError(t, err)

	localPath := filepath.Join(t.TempDir(), "out_ds")
	err = DownloadBlob(ctx, bucket, localPath, "artifacts/out_ds")
	require.NoError(t, err)

	_, statErr := os.Stat(localPath)
	assert.Error(t, statErr)
	assert.True(t, os.IsNotExist(statErr))
}

func TestDownloadBlob_EmptyListingIsNoOp(t *testing.T) {
	ctx := context.Background()
	bucket := memblob.OpenBucket(nil)
	defer bucket.Close()

	localPath := filepath.Join(t.TempDir(), "missing")
	err := DownloadBlob(ctx, bucket, localPath, "artifacts/missing")
	require.NoError(t, err)
}

func TestDownloadBlob_RejectsTraversalKey(t *testing.T) {
	ctx := context.Background()
	bucket := memblob.OpenBucket(nil)
	defer bucket.Close()

	// Prefix listing for artifacts/step also returns this sibling-escaping key.
	err := bucket.WriteAll(ctx, "artifacts/step/../../etc/passwd", []byte("secret"), nil)
	require.NoError(t, err)

	// Nest destRoot under an outer sandbox so the cleaned escape target is
	// well-defined and observable (Join(out, "../../etc/passwd") leaves destRoot).
	outer := t.TempDir()
	destRoot := filepath.Join(outer, "dest")
	require.NoError(t, os.MkdirAll(destRoot, 0o755))
	localPath := filepath.Join(destRoot, "out")

	err = DownloadBlob(ctx, bucket, localPath, "artifacts/step")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unexpected object key")

	escaped := filepath.Clean(filepath.Join(localPath, "../../etc/passwd"))
	require.Equal(t, filepath.Join(outer, "etc", "passwd"), escaped)
	_, statErr := os.Stat(escaped)
	assert.Error(t, statErr)
	assert.True(t, os.IsNotExist(statErr), "traversal key must not write outside destination")
}

func TestDownloadListedObject_RejectsEscapingKeys(t *testing.T) {
	ctx := context.Background()
	bucket := memblob.OpenBucket(nil)
	defer bucket.Close()

	tests := []struct {
		name           string
		normalizedBlob string
		objKey         string
	}{
		{
			name:           "nested dotdot escape",
			normalizedBlob: "artifacts/step",
			objKey:         "artifacts/step/../../etc/passwd",
		},
		{
			name:           "single segment escape",
			normalizedBlob: "artifacts/step",
			objKey:         "artifacts/step/../secret",
		},
		{
			name:           "deep nested escape",
			normalizedBlob: "artifacts/step",
			objKey:         "artifacts/step/a/b/../../../etc/passwd",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			destRoot := t.TempDir()
			err := downloadListedObject(ctx, bucket, destRoot, tt.normalizedBlob, &blob.ListObject{Key: tt.objKey})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "unexpected object key")
		})
	}
}

func TestNormalizeBucketURLForBlobOpen(t *testing.T) {
	t.Run("converts minio URL to s3 URL", func(t *testing.T) {
		got := normalizeBucketURLForBlobOpen("minio://mlpipeline?prefix=v2/artifacts/root")
		assert.Equal(t, "s3://mlpipeline?prefix=v2/artifacts/root", got)
	})

	t.Run("leaves other schemes untouched", func(t *testing.T) {
		got := normalizeBucketURLForBlobOpen("s3://mlpipeline?prefix=v2/artifacts/root")
		assert.Equal(t, "s3://mlpipeline?prefix=v2/artifacts/root", got)
	})
}

func TestGetGCSTokenClientOmitsConfiguredTokenKeyFromErrors(t *testing.T) {
	const key = "custom-token-field"
	session := &SessionInfo{Params: map[string]string{"secretName": "gcs-provider", "tokenKey": key}}
	for _, tc := range []struct {
		name string
		data map[string][]byte
	}{
		{name: "missing"},
		{name: "empty", data: map[string][]byte{key: {}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewClientset(&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "gcs-provider", Namespace: "testnamespace"},
				Data:       tc.data,
			})
			_, err := getGCSTokenClient(context.Background(), "testnamespace", session, client)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), key)
			assert.Contains(t, err.Error(), `name="gcs-provider"`)
			assert.Contains(t, err.Error(), `namespace="testnamespace"`)
			assert.Contains(t, err.Error(), "missing or empty token")
		})
	}
}

func TestGetGCSTokenClientSecretLookupError(t *testing.T) {
	session := &SessionInfo{Params: map[string]string{"secretName": "gcs-provider", "tokenKey": "custom-token-field"}}
	_, err := getGCSTokenClient(context.Background(), "testnamespace", session, fake.NewClientset())
	require.Error(t, err)
	assert.True(t, apierrors.IsNotFound(err))
	assert.Contains(t, err.Error(), `name="gcs-provider"`)
	assert.Contains(t, err.Error(), `namespace="testnamespace"`)
	assert.NotContains(t, err.Error(), "custom-token-field")
}
