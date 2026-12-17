// Copyright 2025 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package common

import (
	"os"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// NOTE: These tests use viper.Reset() which mutates the global viper singleton.
// Do not add t.Parallel() to these subtests — the shared viper state would race.

func TestWorkflowIdentityMode(t *testing.T) {
	for _, value := range []string{"", "enforce", "audit", "true", "false", "legacy", "AUDIT", " audit"} {
		t.Run("value="+value, func(t *testing.T) {
			viper.Reset()
			t.Cleanup(viper.Reset)
			t.Setenv(WorkflowIdentityMode, value)
			viper.AutomaticEnv()
			mode, err := GetWorkflowIdentityMode()
			if value == "" || value == "enforce" || value == "audit" {
				require.NoError(t, err)
				expected := value
				if expected == "" {
					expected = "enforce"
				}
				assert.Equal(t, expected, mode)
				require.NoError(t, InitializeWorkflowIdentityMode())
			} else {
				require.Error(t, err)
				require.Error(t, InitializeWorkflowIdentityMode())
			}
		})
	}
}

func TestGetStringConfigWithDefault(t *testing.T) {
	tests := []struct {
		name     string
		setEnv   bool
		envValue string
		expected string
	}{
		{
			name:     "returns default when config not set",
			setEnv:   false,
			expected: "my-default",
		},
		{
			name:     "returns config value when set via env var",
			setEnv:   true,
			envValue: "custom-value",
			expected: "custom-value",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			viper.Reset()

			if testCase.setEnv {
				t.Setenv("TEST_STRING_CONFIG", testCase.envValue)
				viper.AutomaticEnv()
			}

			result := GetStringConfigWithDefault("TEST_STRING_CONFIG", "my-default")
			assert.Equal(t, testCase.expected, result)
		})
	}
}

func TestGetBoolConfigWithDefault(t *testing.T) {
	tests := []struct {
		name         string
		setEnv       bool
		envValue     string
		defaultValue bool
		expected     bool
	}{
		{
			name:         "returns default true when config not set",
			setEnv:       false,
			defaultValue: true,
			expected:     true,
		},
		{
			name:         "returns default false when config not set",
			setEnv:       false,
			defaultValue: false,
			expected:     false,
		},
		{
			name:         "returns parsed true from env var",
			setEnv:       true,
			envValue:     "true",
			defaultValue: false,
			expected:     true,
		},
		{
			name:         "returns parsed false from env var",
			setEnv:       true,
			envValue:     "false",
			defaultValue: true,
			expected:     false,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			viper.Reset()

			if testCase.setEnv {
				t.Setenv("TEST_BOOL_CONFIG", testCase.envValue)
				viper.AutomaticEnv()
			}

			result := GetBoolConfigWithDefault("TEST_BOOL_CONFIG", testCase.defaultValue)
			assert.Equal(t, testCase.expected, result)
		})
	}
}

func TestGetFloat64ConfigWithDefault(t *testing.T) {
	tests := []struct {
		name     string
		setEnv   bool
		envValue string
		expected float64
	}{
		{
			name:     "returns default when not set",
			setEnv:   false,
			expected: 3.14,
		},
		{
			name:     "returns float value when set",
			setEnv:   true,
			envValue: "2.718",
			expected: 2.718,
		},
		{
			name:     "returns zero when env var is not a valid float",
			setEnv:   true,
			envValue: "not-a-number",
			expected: 0,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			viper.Reset()

			if testCase.setEnv {
				t.Setenv("TEST_FLOAT_CONFIG", testCase.envValue)
				viper.AutomaticEnv()
			}

			result := GetFloat64ConfigWithDefault("TEST_FLOAT_CONFIG", 3.14)
			assert.InDelta(t, testCase.expected, result, 0.001)
		})
	}
}

func TestGetIntConfigWithDefault(t *testing.T) {
	tests := []struct {
		name     string
		setEnv   bool
		envValue string
		expected int
	}{
		{
			name:     "returns default when not set",
			setEnv:   false,
			expected: 42,
		},
		{
			name:     "returns int value when set",
			setEnv:   true,
			envValue: "100",
			expected: 100,
		},
		{
			name:     "returns zero when env var is not a valid int",
			setEnv:   true,
			envValue: "not-a-number",
			expected: 0,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			viper.Reset()

			if testCase.setEnv {
				t.Setenv("TEST_INT_CONFIG", testCase.envValue)
				viper.AutomaticEnv()
			}

			result := GetIntConfigWithDefault("TEST_INT_CONFIG", 42)
			assert.Equal(t, testCase.expected, result)
		})
	}
}

func TestGetMapConfig(t *testing.T) {
	tests := []struct {
		name     string
		setValue bool
		expected map[string]string
	}{
		{
			name:     "returns nil when config not set",
			setValue: false,
			expected: nil,
		},
		{
			name:     "returns map when config is set",
			setValue: true,
			expected: map[string]string{
				"key1": "value1",
				"key2": "value2",
			},
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			viper.Reset()

			if testCase.setValue {
				viper.Set("TEST_MAP_CONFIG", map[string]string{
					"key1": "value1",
					"key2": "value2",
				})
			}

			result := GetMapConfig("TEST_MAP_CONFIG")
			assert.Equal(t, testCase.expected, result)
		})
	}
}

func TestGetBoolFromStringWithDefault(t *testing.T) {
	tests := []struct {
		name         string
		value        string
		defaultValue bool
		expected     bool
	}{
		{
			name:         "true string returns true",
			value:        "true",
			defaultValue: false,
			expected:     true,
		},
		{
			name:         "false string returns false",
			value:        "false",
			defaultValue: true,
			expected:     false,
		},
		{
			name:         "1 returns true",
			value:        "1",
			defaultValue: false,
			expected:     true,
		},
		{
			name:         "empty string returns default value",
			value:        "",
			defaultValue: true,
			expected:     true,
		},
		{
			name:         "invalid string returns default value",
			value:        "invalid",
			defaultValue: false,
			expected:     false,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			result := GetBoolFromStringWithDefault(testCase.value, testCase.defaultValue)
			assert.Equal(t, testCase.expected, result)
		})
	}
}

func TestGetStringConfig_WhenSet(t *testing.T) {
	viper.Reset()
	t.Setenv("TEST_REQUIRED_STRING", "hello")
	viper.AutomaticEnv()

	result := GetStringConfig("TEST_REQUIRED_STRING")
	assert.Equal(t, "hello", result)
}

func TestGetDurationConfig_WhenSet(t *testing.T) {
	viper.Reset()
	t.Setenv("TEST_DURATION", "5s")
	viper.AutomaticEnv()

	result := GetDurationConfig("TEST_DURATION")
	assert.Equal(t, 5*time.Second, result)
}

func TestConfigWrapperDefaults(t *testing.T) {
	tests := []struct {
		name     string
		getter   func() interface{}
		expected interface{}
	}{
		{
			name:     "IsNamespaceRequiredForPipelines defaults to false",
			getter:   func() interface{} { return IsNamespaceRequiredForPipelines() },
			expected: false,
		},
		{
			name:     "IsMultiUserMode defaults to false",
			getter:   func() interface{} { return IsMultiUserMode() },
			expected: false,
		},
		{
			name:     "IsMultiUserSharedReadMode defaults to false",
			getter:   func() interface{} { return IsMultiUserSharedReadMode() },
			expected: false,
		},
		{
			name:     "GetPodNamespace defaults to kubeflow",
			getter:   func() interface{} { return GetPodNamespace() },
			expected: DefaultPodNamespace,
		},

		{
			name:     "GetKubeflowUserIDHeader defaults to GoogleIAPUserIdentityHeader",
			getter:   func() interface{} { return GetKubeflowUserIDHeader() },
			expected: GoogleIAPUserIdentityHeader,
		},
		{
			name:     "GetKubeflowUserIDPrefix defaults to GoogleIAPUserIdentityPrefix",
			getter:   func() interface{} { return GetKubeflowUserIDPrefix() },
			expected: GoogleIAPUserIdentityPrefix,
		},
		{
			name:     "GetTokenReviewAudience defaults to DefaultTokenReviewAudience",
			getter:   func() interface{} { return GetTokenReviewAudience() },
			expected: DefaultTokenReviewAudience,
		},
		{
			name:     "GetMLPipelineGRPCBackoffBaseDelay defaults to empty string",
			getter:   func() interface{} { return GetMLPipelineGRPCBackoffBaseDelay() },
			expected: "",
		},
		{
			name:     "GetMLPipelineGRPCBackoffMultiplier defaults to empty string",
			getter:   func() interface{} { return GetMLPipelineGRPCBackoffMultiplier() },
			expected: "",
		},
		{
			name:     "GetMLPipelineGRPCBackoffJitter defaults to empty string",
			getter:   func() interface{} { return GetMLPipelineGRPCBackoffJitter() },
			expected: "",
		},
		{
			name:     "GetMLPipelineGRPCBackoffMaxDelay defaults to empty string",
			getter:   func() interface{} { return GetMLPipelineGRPCBackoffMaxDelay() },
			expected: "",
		},
		{
			name:     "GetMLPipelineGRPCMinConnectTimeout defaults to empty string",
			getter:   func() interface{} { return GetMLPipelineGRPCMinConnectTimeout() },
			expected: "",
		},
		{
			name:     "GetKFPRuntimeRPCAttemptTimeout defaults to empty string",
			getter:   func() interface{} { return GetKFPRuntimeRPCAttemptTimeout() },
			expected: "",
		},
		{
			name:     "GetKFPRuntimeRPCTotalTimeout defaults to empty string",
			getter:   func() interface{} { return GetKFPRuntimeRPCTotalTimeout() },
			expected: "",
		},
		{
			name:     "GetKFPRuntimeRPCMaxAttempts defaults to empty string",
			getter:   func() interface{} { return GetKFPRuntimeRPCMaxAttempts() },
			expected: "",
		},
		{
			name:     "GetKFPRuntimeRPCInitialBackoff defaults to empty string",
			getter:   func() interface{} { return GetKFPRuntimeRPCInitialBackoff() },
			expected: "",
		},
		{
			name:     "GetKFPRuntimeRPCMaxBackoff defaults to empty string",
			getter:   func() interface{} { return GetKFPRuntimeRPCMaxBackoff() },
			expected: "",
		},
		{
			name:     "GetKFPRuntimeRPCWriteTimeout defaults to empty string",
			getter:   func() interface{} { return GetKFPRuntimeRPCWriteTimeout() },
			expected: "",
		},
		{
			name:     "GetMetadataTLSEnabled defaults to false",
			getter:   func() interface{} { return GetMetadataTLSEnabled() },
			expected: false,
		},
		{
			name:     "GetCaBundleSecretName defaults to empty string",
			getter:   func() interface{} { return GetCaBundleSecretName() },
			expected: "",
		},
		{
			name:     "GetCABundleKey defaults to empty string",
			getter:   func() interface{} { return GetCABundleKey() },
			expected: "",
		},
		{
			name:     "GetCaBundleConfigMapName defaults to empty string",
			getter:   func() interface{} { return GetCaBundleConfigMapName() },
			expected: "",
		},
		{
			name:     "GetCompiledPipelineSpecPatch defaults to empty JSON object",
			getter:   func() interface{} { return GetCompiledPipelineSpecPatch() },
			expected: "{}",
		},
		{
			name:     "GetDefaultSecurityContextRunAsUser defaults to empty string",
			getter:   func() interface{} { return GetDefaultSecurityContextRunAsUser() },
			expected: "",
		},
		{
			name:     "GetDefaultSecurityContextRunAsGroup defaults to empty string",
			getter:   func() interface{} { return GetDefaultSecurityContextRunAsGroup() },
			expected: "",
		},
		{
			name:     "GetDefaultSecurityContextRunAsNonRoot defaults to empty string",
			getter:   func() interface{} { return GetDefaultSecurityContextRunAsNonRoot() },
			expected: "",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			viper.Reset()
			result := testCase.getter()
			assert.Equal(t, testCase.expected, result)
		})
	}
}

func TestConfigWrapperCustomValues(t *testing.T) {
	tests := []struct {
		name        string
		envKey      string
		envValue    string
		useViperSet bool
		getter      func() interface{}
		expected    interface{}
	}{
		{
			name:     "IsNamespaceRequiredForPipelines with custom true",
			envKey:   RequireNamespaceForPipelines,
			envValue: "true",
			getter:   func() interface{} { return IsNamespaceRequiredForPipelines() },
			expected: true,
		},
		{
			name:     "IsMultiUserMode with custom true",
			envKey:   MultiUserMode,
			envValue: "true",
			getter:   func() interface{} { return IsMultiUserMode() },
			expected: true,
		},
		{
			name:     "IsMultiUserSharedReadMode with custom true",
			envKey:   MultiUserModeSharedReadAccess,
			envValue: "true",
			getter:   func() interface{} { return IsMultiUserSharedReadMode() },
			expected: true,
		},
		{
			name:     "GetPodNamespace with custom namespace",
			envKey:   PodNamespace,
			envValue: "custom-ns",
			getter:   func() interface{} { return GetPodNamespace() },
			expected: "custom-ns",
		},

		{
			name:     "GetKubeflowUserIDHeader with custom header",
			envKey:   KubeflowUserIDHeader,
			envValue: "x-custom-user-header",
			getter:   func() interface{} { return GetKubeflowUserIDHeader() },
			expected: "x-custom-user-header",
		},
		{
			name:     "GetKubeflowUserIDPrefix with custom prefix",
			envKey:   KubeflowUserIDPrefix,
			envValue: "custom-prefix:",
			getter:   func() interface{} { return GetKubeflowUserIDPrefix() },
			expected: "custom-prefix:",
		},
		{
			name:     "GetTokenReviewAudience with custom audience",
			envKey:   TokenReviewAudience,
			envValue: "custom.audience.org",
			getter:   func() interface{} { return GetTokenReviewAudience() },
			expected: "custom.audience.org",
		},
		{
			name:     "TokenAudienceForRun appends run ID to custom audience",
			envKey:   TokenReviewAudience,
			envValue: "custom.audience.org",
			getter:   func() interface{} { return TokenAudienceForRun("run-abc") },
			expected: "custom.audience.org/runs/run-abc",
		},
		{
			name:     "GetMLPipelineGRPCBackoffBaseDelay with custom value",
			envKey:   MLPipelineGRPCBackoffBaseDelay,
			envValue: "2s",
			getter:   func() interface{} { return GetMLPipelineGRPCBackoffBaseDelay() },
			expected: "2s",
		},
		{
			name:     "GetMLPipelineGRPCBackoffMultiplier with custom value",
			envKey:   MLPipelineGRPCBackoffMultiplier,
			envValue: "1.8",
			getter:   func() interface{} { return GetMLPipelineGRPCBackoffMultiplier() },
			expected: "1.8",
		},
		{
			name:     "GetMLPipelineGRPCBackoffJitter with custom value",
			envKey:   MLPipelineGRPCBackoffJitter,
			envValue: "0.3",
			getter:   func() interface{} { return GetMLPipelineGRPCBackoffJitter() },
			expected: "0.3",
		},
		{
			name:     "GetMLPipelineGRPCBackoffMaxDelay with custom value",
			envKey:   MLPipelineGRPCBackoffMaxDelay,
			envValue: "30s",
			getter:   func() interface{} { return GetMLPipelineGRPCBackoffMaxDelay() },
			expected: "30s",
		},
		{
			name:     "GetMLPipelineGRPCMinConnectTimeout with custom value",
			envKey:   MLPipelineGRPCMinConnectTimeout,
			envValue: "15s",
			getter:   func() interface{} { return GetMLPipelineGRPCMinConnectTimeout() },
			expected: "15s",
		},
		{
			name:     "GetKFPRuntimeRPCAttemptTimeout with custom value",
			envKey:   KFPRuntimeRPCAttemptTimeout,
			envValue: "2s",
			getter:   func() interface{} { return GetKFPRuntimeRPCAttemptTimeout() },
			expected: "2s",
		},
		{
			name:     "GetKFPRuntimeRPCTotalTimeout with custom value",
			envKey:   KFPRuntimeRPCTotalTimeout,
			envValue: "20s",
			getter:   func() interface{} { return GetKFPRuntimeRPCTotalTimeout() },
			expected: "20s",
		},
		{
			name:     "GetKFPRuntimeRPCMaxAttempts with custom value",
			envKey:   KFPRuntimeRPCMaxAttempts,
			envValue: "5",
			getter:   func() interface{} { return GetKFPRuntimeRPCMaxAttempts() },
			expected: "5",
		},
		{
			name:     "GetKFPRuntimeRPCInitialBackoff with custom value",
			envKey:   KFPRuntimeRPCInitialBackoff,
			envValue: "50ms",
			getter:   func() interface{} { return GetKFPRuntimeRPCInitialBackoff() },
			expected: "50ms",
		},
		{
			name:     "GetKFPRuntimeRPCMaxBackoff with custom value",
			envKey:   KFPRuntimeRPCMaxBackoff,
			envValue: "2s",
			getter:   func() interface{} { return GetKFPRuntimeRPCMaxBackoff() },
			expected: "2s",
		},
		{
			name:     "GetKFPRuntimeRPCWriteTimeout with custom value",
			envKey:   KFPRuntimeRPCWriteTimeout,
			envValue: "45s",
			getter:   func() interface{} { return GetKFPRuntimeRPCWriteTimeout() },
			expected: "45s",
		},
		{
			name:     "GetMetadataTLSEnabled with custom true",
			envKey:   MetadataTLSEnabled,
			envValue: "true",
			getter:   func() interface{} { return GetMetadataTLSEnabled() },
			expected: true,
		},
		{
			name:     "GetCaBundleSecretName with custom value",
			envKey:   CaBundleSecretName,
			envValue: "my-ca-secret",
			getter:   func() interface{} { return GetCaBundleSecretName() },
			expected: "my-ca-secret",
		},
		{
			name:     "GetCABundleKey with custom value",
			envKey:   CaBundleKeyName,
			envValue: "ca.crt",
			getter:   func() interface{} { return GetCABundleKey() },
			expected: "ca.crt",
		},
		{
			name:     "GetCaBundleConfigMapName with custom value",
			envKey:   CaBundleConfigMapName,
			envValue: "my-ca-configmap",
			getter:   func() interface{} { return GetCaBundleConfigMapName() },
			expected: "my-ca-configmap",
		},
		{
			name:     "GetCompiledPipelineSpecPatch with custom JSON",
			envKey:   CompiledPipelineSpecPatch,
			envValue: `{"nodeSelector":{"gpu":"true"}}`,
			getter:   func() interface{} { return GetCompiledPipelineSpecPatch() },
			expected: `{"nodeSelector":{"gpu":"true"}}`,
		},
		{
			name:     "GetDefaultSecurityContextRunAsUser with custom value",
			envKey:   DefaultSecurityContextRunAsUser,
			envValue: "1000",
			getter:   func() interface{} { return GetDefaultSecurityContextRunAsUser() },
			expected: "1000",
		},
		{
			name:     "GetDefaultSecurityContextRunAsGroup with custom value",
			envKey:   DefaultSecurityContextRunAsGroup,
			envValue: "2000",
			getter:   func() interface{} { return GetDefaultSecurityContextRunAsGroup() },
			expected: "2000",
		},
		{
			name:     "GetDefaultSecurityContextRunAsNonRoot with custom value",
			envKey:   DefaultSecurityContextRunAsNonRoot,
			envValue: "true",
			getter:   func() interface{} { return GetDefaultSecurityContextRunAsNonRoot() },
			expected: "true",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			viper.Reset()
			if testCase.useViperSet {
				viper.Set(testCase.envKey, testCase.envValue)
			} else {
				t.Setenv(testCase.envKey, testCase.envValue)
				viper.AutomaticEnv()
			}

			result := testCase.getter()
			assert.Equal(t, testCase.expected, result)
		})
	}
}

// TestRunGarbageCollectionConfigEnvVars locks the contract that the apiserver
// deployment relies on: viper.AutomaticEnv() uppercases the config key to
// derive the env var name. If these names drift, the GC silently falls back
// to its disabled/default values.
func TestRunGarbageCollectionConfigEnvVars(t *testing.T) {
	t.Run("retention times read from uppercased env vars", func(t *testing.T) {
		viper.Reset()
		t.Setenv("RUNS_RETENTION_TIME", "720h")
		t.Setenv("ARCHIVED_RUNS_RETENTION_TIME", "2160h")
		viper.AutomaticEnv()

		assert.Equal(t, 720*time.Hour, GetRunsRetentionTime())
		assert.Equal(t, 2160*time.Hour, GetArchivedRunsRetentionTime())
	})

	t.Run("interval and batch size read from uppercased env vars", func(t *testing.T) {
		viper.Reset()
		t.Setenv("RUNS_GC_INTERVAL", "1h")
		t.Setenv("RUNS_GC_BATCH_SIZE", "250")
		viper.AutomaticEnv()

		assert.Equal(t, time.Hour, GetRunsGCInterval())
		assert.Equal(t, 250, GetRunsGCBatchSize())
	})

	t.Run("empty retention keeps GC disabled", func(t *testing.T) {
		viper.Reset()
		viper.AutomaticEnv()

		assert.Equal(t, time.Duration(0), GetRunsRetentionTime())
		assert.Equal(t, time.Duration(0), GetArchivedRunsRetentionTime())
	})

	t.Run("non-positive interval and batch size fall back to defaults", func(t *testing.T) {
		viper.Reset()
		t.Setenv("RUNS_GC_INTERVAL", "0s")
		t.Setenv("RUNS_GC_BATCH_SIZE", "0")
		viper.AutomaticEnv()

		assert.Equal(t, 6*time.Hour, GetRunsGCInterval())
		assert.Equal(t, 100, GetRunsGCBatchSize())
	})

	t.Run("batch size exceeding upper bound is clamped to 1000", func(t *testing.T) {
		viper.Reset()
		t.Setenv("RUNS_GC_BATCH_SIZE", "5000")
		viper.AutomaticEnv()

		assert.Equal(t, 1000, GetRunsGCBatchSize())
	})
}

func TestGetClusterDomain(t *testing.T) {
	tests := []struct {
		name           string
		envValue       string
		setEnv         bool
		expectedDomain string
	}{
		{
			name:           "returns default when env var not set",
			envValue:       "",
			setEnv:         false,
			expectedDomain: DefaultClusterDomain,
		},
		{
			name:           "returns default when env var is empty string",
			envValue:       "",
			setEnv:         true,
			expectedDomain: DefaultClusterDomain,
		},
		{
			name:           "returns custom domain when env var is set",
			envValue:       "cluster.test",
			setEnv:         true,
			expectedDomain: "cluster.test",
		},
		{
			name:           "returns custom domain with different TLD",
			envValue:       "my.custom.domain",
			setEnv:         true,
			expectedDomain: "my.custom.domain",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			// Reset viper for each test
			viper.Reset()

			if testCase.setEnv {
				t.Setenv(ClusterDomain, testCase.envValue)
				viper.AutomaticEnv()
			}

			result := GetClusterDomain()
			assert.Equal(t, testCase.expectedDomain, result)
		})
	}
}

func TestGetMLPipelineServiceName(t *testing.T) {
	tests := []struct {
		name         string
		envValue     string
		setEnv       bool
		expectedName string
	}{
		{
			name:         "returns default when env var not set",
			envValue:     "",
			setEnv:       false,
			expectedName: DefaultMLPipelineServiceName,
		},
		{
			name:         "returns default when env var is empty string",
			envValue:     "",
			setEnv:       true,
			expectedName: DefaultMLPipelineServiceName,
		},
		{
			name:         "returns custom name when env var is set",
			envValue:     "custom-ml-pipeline",
			setEnv:       true,
			expectedName: "custom-ml-pipeline",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			viper.Reset()

			if testCase.setEnv {
				t.Setenv(MLPipelineServiceName, testCase.envValue)
				viper.AutomaticEnv()
			}

			result := GetMLPipelineServiceName()
			assert.Equal(t, testCase.expectedName, result)
		})
	}
}

func TestGetMetadataServiceName(t *testing.T) {
	tests := []struct {
		name         string
		envValue     string
		setEnv       bool
		expectedName string
	}{
		{
			name:         "returns default when env var not set",
			envValue:     "",
			setEnv:       false,
			expectedName: DefaultMetadataServiceName,
		},
		{
			name:         "returns default when env var is empty string",
			envValue:     "",
			setEnv:       true,
			expectedName: DefaultMetadataServiceName,
		},
		{
			name:         "returns custom name when env var is set",
			envValue:     "custom-metadata-service",
			setEnv:       true,
			expectedName: "custom-metadata-service",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			viper.Reset()

			if testCase.setEnv {
				t.Setenv(MetadataServiceName, testCase.envValue)
				viper.AutomaticEnv()
			}

			result := GetMetadataServiceName()
			assert.Equal(t, testCase.expectedName, result)
		})
	}
}

func TestGetPluginLimitsConfigDefaults(t *testing.T) {
	t.Cleanup(viper.Reset)
	viper.Reset()

	limits, err := GetPluginLimitsConfig()
	require.NoError(t, err)

	assert.Equal(t, DefaultPluginMaxKeys, limits.MaxKeys)
	assert.Equal(t, DefaultPluginMaxPayloadBytes, limits.MaxPayloadBytes)
	assert.Equal(t, DefaultPluginMaxTotalPayloadBytes, limits.MaxTotalPayloadBytes)
	assert.Equal(t, DefaultPluginMaxNestingDepth, limits.MaxNestingDepth)
}

func TestGetPluginLimitsConfigOverrides(t *testing.T) {
	t.Cleanup(viper.Reset)
	viper.Reset()

	viper.Set(PluginMaxKeys, "8")
	viper.Set(PluginMaxPayloadBytes, "32768")
	viper.Set(PluginMaxTotalPayloadBytes, "131072")
	viper.Set(PluginMaxNestingDepth, "6")

	limits, err := GetPluginLimitsConfig()
	require.NoError(t, err)

	assert.Equal(t, 8, limits.MaxKeys)
	assert.Equal(t, 32768, limits.MaxPayloadBytes)
	assert.Equal(t, 131072, limits.MaxTotalPayloadBytes)
	assert.Equal(t, 6, limits.MaxNestingDepth)
}

func TestGetPluginLimitsConfigRejectsInvalidValues(t *testing.T) {
	tests := []struct {
		name      string
		key       string
		value     string
		wantError string
	}{
		{
			name:      "reject zero max keys",
			key:       PluginMaxKeys,
			value:     "0",
			wantError: PluginMaxKeys,
		},
		{
			name:      "reject negative max payload bytes",
			key:       PluginMaxPayloadBytes,
			value:     "-1",
			wantError: PluginMaxPayloadBytes,
		},
		{
			name:      "reject malformed max total payload bytes",
			key:       PluginMaxTotalPayloadBytes,
			value:     "not-a-number",
			wantError: PluginMaxTotalPayloadBytes,
		},
		{
			name:      "reject empty max nesting depth",
			key:       PluginMaxNestingDepth,
			value:     "",
			wantError: PluginMaxNestingDepth,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Cleanup(viper.Reset)
			viper.Reset()

			viper.Set(tt.key, tt.value)

			_, err := GetPluginLimitsConfig()
			require.Error(t, err)
			assert.ErrorContains(t, err, tt.wantError)
		})
	}
}

func TestGetPluginLimitsConfigRejectsOverflow(t *testing.T) {
	t.Cleanup(viper.Reset)
	viper.Reset()

	viper.Set(PluginMaxPayloadBytes, "999999999999999999999999999999")

	_, err := GetPluginLimitsConfig()
	require.Error(t, err)
	assert.ErrorContains(t, err, PluginMaxPayloadBytes)
}

func TestGetPluginLimitsConfigRejectsCrossFieldInvariant(t *testing.T) {
	t.Cleanup(viper.Reset)
	viper.Reset()

	viper.Set(PluginMaxPayloadBytes, "1024")
	viper.Set(PluginMaxTotalPayloadBytes, "512")

	_, err := GetPluginLimitsConfig()
	require.Error(t, err)
	assert.ErrorContains(t, err, PluginMaxTotalPayloadBytes)
}

func TestGetPluginLimitsConfigConflictingSourceUsesGetterContract(t *testing.T) {
	t.Cleanup(func() {
		require.NoError(t, os.Unsetenv(PluginMaxKeys))
		viper.Reset()
	})
	viper.Reset()
	viper.AutomaticEnv()

	require.NoError(t, os.Setenv(PluginMaxKeys, "7"))
	viper.Set(PluginMaxKeys, "9")

	limits, err := GetPluginLimitsConfig()
	require.NoError(t, err)
	assert.Equal(t, 9, limits.MaxKeys)
}

func TestValidateServiceAccountAllowList_AllowedSA(t *testing.T) {
	viper.Reset()
	viper.Set(AllowedServiceAccountsFlag, "custom-sa")
	err := ValidateServiceAccountAllowList("custom-sa")
	assert.Nil(t, err)
}

func TestValidateServiceAccountAllowList_DisallowedSA(t *testing.T) {
	viper.Reset()
	viper.Set(AllowedServiceAccountsFlag, "other-sa")
	err := ValidateServiceAccountAllowList("evil-sa")
	require.NotNil(t, err)
	assert.Contains(t, err.Error(), "not allowed")
}

func TestValidateServiceAccountAllowList_DefaultAlwaysAllowed(t *testing.T) {
	viper.Reset()
	err := ValidateServiceAccountAllowList(DefaultPipelineRunnerServiceAccount)
	assert.Nil(t, err)
}

func TestValidateServiceAccountAllowList_EmptyListRejectsCustom(t *testing.T) {
	viper.Reset()
	err := ValidateServiceAccountAllowList("custom-sa")
	require.NotNil(t, err)
	assert.Contains(t, err.Error(), "not allowed")
}

func TestValidateServiceAccountAllowList_MultipleSAs(t *testing.T) {
	viper.Reset()
	viper.Set(AllowedServiceAccountsFlag, "sa1,sa2,sa3")
	err := ValidateServiceAccountAllowList("sa2")
	assert.Nil(t, err)
}

func TestValidateServiceAccountAllowList_WhitespaceTrimming(t *testing.T) {
	viper.Reset()
	viper.Set(AllowedServiceAccountsFlag, " sa1 , sa2 ")
	err := ValidateServiceAccountAllowList("sa1")
	assert.Nil(t, err)
}

func TestValidateServiceAccountAllowList_EmptyStringAllowed(t *testing.T) {
	viper.Reset()
	err := ValidateServiceAccountAllowList("")
	assert.Nil(t, err)
}

func TestValidateServiceAccountAllowList_ErrorDoesNotLeakAllowList(t *testing.T) {
	viper.Reset()
	viper.Set(AllowedServiceAccountsFlag, "secret-sa-1,secret-sa-2")
	err := ValidateServiceAccountAllowList("evil-sa")
	require.NotNil(t, err)
	assert.NotContains(t, err.Error(), "secret-sa-1")
	assert.NotContains(t, err.Error(), "secret-sa-2")
}

func TestValidateServiceAccountAllowList_ConfiguredDefaultAllowed(t *testing.T) {
	viper.Reset()
	viper.Set(DefaultPipelineRunnerServiceAccountFlag, "my-runner")
	err := ValidateServiceAccountAllowList("my-runner")
	assert.Nil(t, err)
}

func TestGetServiceAccountAuthorizationMode(t *testing.T) {
	for _, tc := range []struct {
		name, value, want string
		invalid           bool
	}{
		{name: "unset", want: "enforce"},
		{name: "empty", want: "enforce"},
		{name: "enforce", value: "enforce", want: "enforce"},
		{name: "audit", value: "audit", want: "audit"},
		{name: "typo", value: "audti", invalid: true},
		{name: "legacy", value: "legacy", invalid: true},
		{name: "case", value: "AUDIT", invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			viper.Reset()
			t.Cleanup(viper.Reset)
			viper.AutomaticEnv()
			viper.AllowEmptyEnv(true)
			if tc.name != "unset" {
				t.Setenv(ServiceAccountAuthorizationMode, tc.value)
			}
			got, err := GetServiceAccountAuthorizationMode()
			if tc.invalid {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestRunsGCIndexConfiguration(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	timeout, err := GetRunsGCIndexBuildTimeout()
	require.NoError(t, err)
	assert.Equal(t, 12*time.Hour, timeout)
	prepareOnly, err := GetRunsGCIndexPrepareOnly()
	require.NoError(t, err)
	assert.False(t, prepareOnly)
	for _, value := range []string{"", "0", "-1h", "12", "tomorrow"} {
		viper.Set(RunsGCIndexBuildTimeout, value)
		require.ErrorContains(t, ValidateRunsGCIndexConfig(), RunsGCIndexBuildTimeout)
	}
	viper.Set(RunsGCIndexBuildTimeout, "48h")
	timeout, err = GetRunsGCIndexBuildTimeout()
	require.NoError(t, err)
	assert.Equal(t, 48*time.Hour, timeout)
	for _, value := range []string{"", "tru", "yes", "2"} {
		viper.Set(RunsGCIndexPrepareOnly, value)
		require.ErrorContains(t, ValidateRunsGCIndexConfig(), RunsGCIndexPrepareOnly)
	}
	viper.Set(RunsGCIndexPrepareOnly, true)
	require.NoError(t, ValidateRunsGCIndexConfig())
	prepareOnly, err = GetRunsGCIndexPrepareOnly()
	require.NoError(t, err)
	assert.True(t, prepareOnly)
}

// The configuration file is reloaded under a running server, but a runtime's
// worker and clients are only set up at startup: what the server answers
// with must not follow the reload.
func TestRuntime_IsFixedOnceTheServerStarted(t *testing.T) {
	setRuntime(t, "", "")

	// Until the server fixes it, as in tests, the configuration decides.
	assert.False(t, UsesKFPRuntime())
	assert.Equal(t, RuntimeEngineArgo, GetRuntimeEngine(), "no engine is named, which means Argo Workflows")
	viper.Set(RuntimeEngine, RuntimeEngineKFP)
	viper.Set(RuntimeExecutor, "docker")
	assert.True(t, UsesKFPRuntime())

	// A server that started for Argo Workflows stays on it.
	viper.Set(RuntimeEngine, RuntimeEngineArgo)
	viper.Set(RuntimeExecutor, "")
	FixRuntime()
	viper.Set(RuntimeEngine, RuntimeEngineKFP)
	viper.Set(RuntimeExecutor, "docker")
	assert.False(t, UsesKFPRuntime(), "a reloaded configuration switched the engine of a running server")
	assert.Equal(t, RuntimeEngineArgo, GetRuntimeEngine())
	assert.Equal(t, "", GetRuntimeExecutor())
	assert.Equal(t, RuntimeEngineKFP, ConfiguredRuntimeEngine(), "the change is still visible, to be reported")
	assert.Equal(t, "docker", ConfiguredRuntimeExecutor(), "the change is still visible, to be reported")

	// And one that started on the KFP runtime keeps it, and its executor.
	FixRuntime()
	viper.Set(RuntimeExecutor, "subprocess")
	assert.Equal(t, "docker", GetRuntimeExecutor())
	viper.Set(RuntimeEngine, "")
	viper.Set(RuntimeExecutor, "")
	assert.True(t, UsesKFPRuntime())
	assert.Equal(t, "docker", GetRuntimeExecutor())
}

// An executor alone does not select the KFP runtime: the engine is one
// setting and the executor of the KFP runtime another.
func TestUsesKFPRuntime_FollowsTheEngineAndNotTheExecutor(t *testing.T) {
	setRuntime(t, "", "docker")
	assert.False(t, UsesKFPRuntime(), "an executor selected the engine")

	setRuntime(t, RuntimeEngineArgo, "")
	assert.False(t, UsesKFPRuntime())

	setRuntime(t, RuntimeEngineKFP, "docker")
	assert.True(t, UsesKFPRuntime())
}

// A server must not start on a selection that names nothing it can run, or
// that says two things: each is refused with what to set instead.
func TestValidateRuntime(t *testing.T) {
	executors := []string{"docker", "subprocess"}
	for _, test := range []struct {
		name, engine, executor string
		wantError              []string
	}{
		{name: "nothing set is Argo Workflows"},
		{name: "Argo Workflows by name", engine: "argo"},
		{name: "the KFP runtime with an executor", engine: "kfp", executor: "subprocess"},
		{
			name: "an engine nobody knows", engine: "tekton",
			wantError: []string{`Runtime.Engine="tekton" is not a supported engine`, "argo, kfp"},
		},
		{
			name: "the engine in other letters", engine: "KFP", executor: "docker",
			wantError: []string{`Runtime.Engine="KFP" is not a supported engine`},
		},
		{
			name: "the KFP runtime without an executor", engine: "kfp",
			wantError: []string{"Runtime.Engine=kfp needs Runtime.Executor", "docker, subprocess"},
		},
		{
			name: "an executor nobody knows", engine: "kfp", executor: "podman",
			wantError: []string{`Runtime.Executor="podman" is not a supported executor`, "docker, subprocess"},
		},
		{
			name: "an executor without the engine it belongs to", executor: "docker",
			wantError: []string{`Runtime.Executor="docker" is set`, "Runtime.Engine=kfp"},
		},
		{
			name: "an executor on Argo Workflows", engine: "argo", executor: "docker",
			wantError: []string{`Runtime.Executor="docker" is set`, "Runtime.Engine=kfp"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			setRuntime(t, test.engine, test.executor)
			err := ValidateRuntime(executors)
			if test.wantError == nil {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			for _, want := range test.wantError {
				assert.Contains(t, err.Error(), want)
			}
		})
	}
}

// setRuntime configures the engine and the executor for one test, as nothing
// had fixed them yet.
func setRuntime(t *testing.T, engine, executor string) {
	t.Helper()
	previousEngine, previousExecutor := viper.Get(RuntimeEngine), viper.Get(RuntimeExecutor)
	t.Cleanup(func() {
		viper.Set(RuntimeEngine, previousEngine)
		viper.Set(RuntimeExecutor, previousExecutor)
		startedWithRuntime.Store(nil)
	})
	startedWithRuntime.Store(nil)
	viper.Set(RuntimeEngine, engine)
	viper.Set(RuntimeExecutor, executor)
}
