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

package common

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/golang/glog"
	"github.com/spf13/viper"
)

const (
	MultiUserMode                           string = "MULTIUSER"
	MultiUserModeSharedReadAccess           string = "MULTIUSER_SHARED_READ"
	PodNamespace                            string = "POD_NAMESPACE"
	DefaultPipelineRunnerServiceAccountFlag string = "DEFAULTPIPELINERUNNERSERVICEACCOUNT"
	AllowedServiceAccountsFlag              string = "ALLOWEDSERVICEACCOUNTS"
	ServiceAccountAuthorizationMode         string = "KFP_SECURITY_SERVICE_ACCOUNT_MODE"
	WorkflowIdentityMode                    string = "KFP_SECURITY_WORKFLOW_IDENTITY_MODE"
	KubeflowUserIDHeader                    string = "KUBEFLOW_USERID_HEADER"
	KubeflowUserIDPrefix                    string = "KUBEFLOW_USERID_PREFIX"
	TokenReviewAudience                     string = "TOKEN_REVIEW_AUDIENCE"
	MLPipelineGRPCBackoffBaseDelay          string = "ML_PIPELINE_GRPC_BACKOFF_BASE_DELAY"
	MLPipelineGRPCBackoffMultiplier         string = "ML_PIPELINE_GRPC_BACKOFF_MULTIPLIER"
	MLPipelineGRPCBackoffJitter             string = "ML_PIPELINE_GRPC_BACKOFF_JITTER"
	MLPipelineGRPCBackoffMaxDelay           string = "ML_PIPELINE_GRPC_BACKOFF_MAX_DELAY"
	MLPipelineGRPCMinConnectTimeout         string = "ML_PIPELINE_GRPC_MIN_CONNECT_TIMEOUT"
	KFPRuntimeRPCAttemptTimeout             string = "KFP_RUNTIME_RPC_ATTEMPT_TIMEOUT"
	KFPRuntimeRPCTotalTimeout               string = "KFP_RUNTIME_RPC_TOTAL_TIMEOUT"
	KFPRuntimeRPCMaxAttempts                string = "KFP_RUNTIME_RPC_MAX_ATTEMPTS"
	KFPRuntimeRPCInitialBackoff             string = "KFP_RUNTIME_RPC_INITIAL_BACKOFF"
	KFPRuntimeRPCMaxBackoff                 string = "KFP_RUNTIME_RPC_MAX_BACKOFF"
	KFPRuntimeRPCWriteTimeout               string = "KFP_RUNTIME_RPC_WRITE_TIMEOUT"
	MetadataTLSEnabled                      string = "METADATA_TLS_ENABLED"
	CaBundleSecretName                      string = "CABUNDLE_SECRET_NAME"
	CaBundleConfigMapName                   string = "CABUNDLE_CONFIGMAP_NAME"
	CaBundleKeyName                         string = "CABUNDLE_KEY_NAME"
	RequireNamespaceForPipelines            string = "REQUIRE_NAMESPACE_FOR_PIPELINES"
	ListRunsFullViewMaxPageSize             string = "LIST_RUNS_FULL_VIEW_MAX_PAGE_SIZE"
	CompiledPipelineSpecPatch               string = "COMPILED_PIPELINE_SPEC_PATCH"
	MLPipelineServiceName                   string = "ML_PIPELINE_SERVICE_NAME"
	MetadataServiceName                     string = "METADATA_SERVICE_NAME"
	ClusterDomain                           string = "CLUSTER_DOMAIN"
	DefaultSecurityContextRunAsUser         string = "DEFAULT_SECURITY_CONTEXT_RUN_AS_USER"
	DefaultSecurityContextRunAsGroup        string = "DEFAULT_SECURITY_CONTEXT_RUN_AS_GROUP"
	DefaultSecurityContextRunAsNonRoot      string = "DEFAULT_SECURITY_CONTEXT_RUN_AS_NON_ROOT"
	DefaultSecurityContextHostUsers         string = "DEFAULT_SECURITY_CONTEXT_HOST_USERS"
	DefaultPVCStorageClass                  string = "DEFAULT_PVC_STORAGE_CLASS"
	PipelineURLAllowedDomains               string = "PIPELINE_URL_ALLOWED_DOMAINS"
	PipelineURLAllowedCIDRs                 string = "PIPELINE_URL_ALLOWED_CIDRS"
	PipelineURLAllowHTTP                    string = "PIPELINE_URL_ALLOW_HTTP"
	PipelineURLTimeout                      string = "PIPELINE_URL_TIMEOUT"
	PipelineURLValidationEnabled            string = "PIPELINE_URL_VALIDATION_ENABLED"
	PluginMaxKeys                           string = "PLUGIN_MAX_KEYS"
	PluginMaxPayloadBytes                   string = "PLUGIN_MAX_PAYLOAD_BYTES"
	PluginMaxTotalPayloadBytes              string = "PLUGIN_MAX_TOTAL_PAYLOAD_BYTES"
	PluginMaxNestingDepth                   string = "PLUGIN_MAX_NESTING_DEPTH"
	WorkflowGCGracePeriodSeconds            string = "WORKFLOW_GC_GRACE_PERIOD_SECONDS"

	// Database credential provider keys. DBCredentialProviderEnabled is the
	// switch: when false, which is the default, the connection is built exactly
	// as it was before providers existed. DBCredentialProvider names which
	// provider to use, and DBTLSCAPath and DBCredentialProviderSettings
	// configure it. None of the three has any effect while the switch is off.
	DBCredentialProviderEnabled  string = "DB_CREDENTIAL_PROVIDER_ENABLED"
	DBCredentialProvider         string = "DB_CREDENTIAL_PROVIDER"
	DBCredentialProviderSettings string = "DB_CREDENTIAL_PROVIDER_SETTINGS"
	DBTLSCAPath                  string = "DB_TLS_CA_PATH"

	// Run garbage collection configuration keys.
	// Disabled by default (zero values).
	RunsRetentionTime         string = "RUNS_RETENTION_TIME"
	ArchivedRunsRetentionTime string = "ARCHIVED_RUNS_RETENTION_TIME"
	RunsGCInterval            string = "RUNS_GC_INTERVAL"
	RunsGCBatchSize           string = "RUNS_GC_BATCH_SIZE"
	RunsGCIndexBuildTimeout   string = "RUNS_GC_INDEX_BUILD_TIMEOUT"
	RunsGCIndexPrepareOnly    string = "RUNS_GC_INDEX_PREPARE_ONLY"
)

type PluginLimitsConfig struct {
	MaxKeys              int
	MaxPayloadBytes      int
	MaxTotalPayloadBytes int
	MaxNestingDepth      int
}

// GetWorkflowGCGracePeriodSeconds returns the grace period in seconds during
// which a workflow without a corresponding DB entry receives a retryable
// response. After the grace period the API server re-reads the live workflow
// and deletes it only when its UID and run ID label identify the orphan; it
// never deletes based on caller-controlled report metadata. This prevents races
// while the run record is being written.
func GetWorkflowGCGracePeriodSeconds() int {
	return GetIntConfigWithDefault(WorkflowGCGracePeriodSeconds, 120)
}

func IsNamespaceRequiredForPipelines() bool {
	return GetBoolConfigWithDefault(RequireNamespaceForPipelines, false)
}

// GetWorkflowIdentityMode validates the temporary expanded identity policy mode.
func GetWorkflowIdentityMode() (string, error) {
	mode := GetStringConfigWithDefault(WorkflowIdentityMode, "enforce")
	switch mode {
	case "", "enforce":
		return "enforce", nil
	case "audit":
		return mode, nil
	default:
		return "", fmt.Errorf("%s must be enforce or audit", WorkflowIdentityMode)
	}
}

// InitializeWorkflowIdentityMode validates configuration at startup and reload.
func InitializeWorkflowIdentityMode() error {
	mode, err := GetWorkflowIdentityMode()
	if err != nil {
		return err
	}
	if mode == "audit" {
		glog.Warningf("security_audit control=workflow_identity mode=audit operation=config reason=audit_enabled disposition=allow_policy_violations; %s=audit permits additional identities without enforcing their policy; restore enforce before 3.0: https://github.com/kubeflow/pipelines/issues/14367", WorkflowIdentityMode)
	}
	return nil
}

func GetStringConfig(configName string) string {
	if !viper.IsSet(configName) {
		glog.Fatalf("Please specify flag %s", configName)
	}
	return viper.GetString(configName)
}

func GetStringConfigWithDefault(configName, value string) string {
	if !viper.IsSet(configName) {
		return value
	}
	return viper.GetString(configName)
}

func GetMapConfig(configName string) map[string]string {
	if !viper.IsSet(configName) {
		glog.Infof("Config %s not specified, skipping", configName)
		return nil
	}
	return viper.GetStringMapString(configName)
}

func GetBoolConfigWithDefault(configName string, value bool) bool {
	if !viper.IsSet(configName) {
		return value
	}
	value, err := strconv.ParseBool(viper.GetString(configName))
	if err != nil {
		glog.Fatalf("Failed converting string to bool %s", viper.GetString(configName))
	}
	return value
}

func GetFloat64ConfigWithDefault(configName string, value float64) float64 {
	if !viper.IsSet(configName) {
		return value
	}
	return viper.GetFloat64(configName)
}

func GetIntConfigWithDefault(configName string, value int) int {
	if !viper.IsSet(configName) {
		return value
	}
	return viper.GetInt(configName)
}

func getPositiveIntConfigWithDefault(configName string, value int) (int, error) {
	if !viper.IsSet(configName) {
		return value, nil
	}

	raw := strings.TrimSpace(viper.GetString(configName))
	if raw == "" {
		return 0, fmt.Errorf("invalid value for %s: must be a positive integer", configName)
	}

	parsed, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid value for %s: %w", configName, err)
	}
	if parsed <= 0 {
		return 0, fmt.Errorf("invalid value for %s: must be > 0", configName)
	}

	return parsed, nil
}

func GetDurationConfig(configName string) time.Duration {
	if !viper.IsSet(configName) {
		glog.Fatalf("Please specify flag %s", configName)
	}
	return viper.GetDuration(configName)
}

func GetDurationConfigWithDefault(configName string, value time.Duration) time.Duration {
	if !viper.IsSet(configName) {
		return value
	}
	raw := strings.TrimSpace(viper.GetString(configName))
	if raw == "" {
		return value
	}
	duration, parseError := time.ParseDuration(raw)
	if parseError != nil {
		glog.Errorf("Failed to parse duration for %s: %v. Using default %v", configName, parseError, value)
		return value
	}
	return duration
}

// RuntimeEngine names what executes runs: RuntimeEngineArgo, which is also
// what an unset or empty value means, or RuntimeEngineKFP.
const RuntimeEngine = "Runtime.Engine"

const (
	// RuntimeEngineArgo executes runs as Argo Workflows on a cluster.
	RuntimeEngineArgo = "argo"
	// RuntimeEngineKFP executes runs on the KFP-owned runtime, which needs
	// neither Kubernetes nor Argo Workflows.
	RuntimeEngineKFP = "kfp"
)

// RuntimeExecutor names the workload executor of the KFP-owned runtime, such
// as "docker". It is required with RuntimeEngineKFP and refused without it.
const RuntimeExecutor = "Runtime.Executor"

// runtimeSelection is the engine a server executes runs on and, for the KFP
// runtime, its executor.
type runtimeSelection struct {
	engine, executor string
}

// startedWithRuntime is what the server started with, once FixRuntime was
// called.
var startedWithRuntime atomic.Pointer[runtimeSelection]

// FixRuntime makes the engine and the executor the server starts with the
// ones it keeps until it exits.
//
// The configuration file is watched and reloaded, but the clients, the
// interceptors and the worker of an engine are only set up at startup. If
// request handling followed a reloaded value, a server that started for Argo
// Workflows would accept runs for a runtime that has no worker, and the other
// way around. Changing either therefore takes a restart.
func FixRuntime() {
	startedWithRuntime.Store(&runtimeSelection{engine: ConfiguredRuntimeEngine(), executor: ConfiguredRuntimeExecutor()})
}

// ConfiguredRuntimeEngine returns the engine the configuration names right
// now, which differs from GetRuntimeEngine after the configuration was
// changed under a running server.
func ConfiguredRuntimeEngine() string {
	if engine := GetStringConfigWithDefault(RuntimeEngine, ""); engine != "" {
		return engine
	}
	return RuntimeEngineArgo
}

// ConfiguredRuntimeExecutor returns the executor the configuration names
// right now, which differs from GetRuntimeExecutor after the configuration
// was changed under a running server.
func ConfiguredRuntimeExecutor() string {
	return GetStringConfigWithDefault(RuntimeExecutor, "")
}

// GetRuntimeEngine returns the engine this server executes runs on.
func GetRuntimeEngine() string {
	if started := startedWithRuntime.Load(); started != nil {
		return started.engine
	}
	return ConfiguredRuntimeEngine()
}

// GetRuntimeExecutor returns the KFP runtime executor this server runs with,
// or "" for an Argo Workflows deployment.
func GetRuntimeExecutor() string {
	if started := startedWithRuntime.Load(); started != nil {
		return started.executor
	}
	return ConfiguredRuntimeExecutor()
}

// ValidateRuntime reports why the server cannot start on the engine and the
// executor it runs with. executors are the executors of the KFP runtime.
func ValidateRuntime(executors []string) error {
	engine, executor := GetRuntimeEngine(), GetRuntimeExecutor()
	known := strings.Join(executors, ", ")
	switch engine {
	case RuntimeEngineArgo:
		if executor != "" {
			return fmt.Errorf("%s=%q is set, and the engine is %s, which has no executor; set %s=%s to execute runs with it, or unset %s",
				RuntimeExecutor, executor, RuntimeEngineArgo, RuntimeEngine, RuntimeEngineKFP, RuntimeExecutor)
		}
	case RuntimeEngineKFP:
		if executor == "" {
			return fmt.Errorf("%s=%s needs %s; use one of: %s", RuntimeEngine, RuntimeEngineKFP, RuntimeExecutor, known)
		}
		if !slices.Contains(executors, executor) {
			return fmt.Errorf("%s=%q is not a supported executor; use one of: %s", RuntimeExecutor, executor, known)
		}
	default:
		return fmt.Errorf("%s=%q is not a supported engine; use one of: %s, %s", RuntimeEngine, engine, RuntimeEngineArgo, RuntimeEngineKFP)
	}
	return nil
}

// UsesKFPRuntime reports whether runs execute on the KFP-owned runtime, which
// needs neither Kubernetes nor Argo Workflows.
func UsesKFPRuntime() bool {
	return GetRuntimeEngine() == RuntimeEngineKFP
}

func IsMultiUserMode() bool {
	return GetBoolConfigWithDefault(MultiUserMode, false)
}

func IsMultiUserSharedReadMode() bool {
	return GetBoolConfigWithDefault(MultiUserModeSharedReadAccess, false)
}

func GetPodNamespace() string {
	return GetStringConfigWithDefault(PodNamespace, DefaultPodNamespace)
}

func GetMLPipelineServiceName() string {
	return GetStringConfigWithDefault(MLPipelineServiceName, DefaultMLPipelineServiceName)
}

func GetMetadataServiceName() string {
	return GetStringConfigWithDefault(MetadataServiceName, DefaultMetadataServiceName)
}

func GetClusterDomain() string {
	return GetStringConfigWithDefault(ClusterDomain, DefaultClusterDomain)
}

func GetBoolFromStringWithDefault(value string, defaultValue bool) bool {
	boolVal, err := strconv.ParseBool(value)
	if err != nil {
		return defaultValue
	}
	return boolVal
}

func GetKubeflowUserIDHeader() string {
	return GetStringConfigWithDefault(KubeflowUserIDHeader, GoogleIAPUserIdentityHeader)
}

func GetKubeflowUserIDPrefix() string {
	return GetStringConfigWithDefault(KubeflowUserIDPrefix, GoogleIAPUserIdentityPrefix)
}

func GetTokenReviewAudience() string {
	return GetStringConfigWithDefault(TokenReviewAudience, DefaultTokenReviewAudience)
}

// TokenAudienceForRun returns the projected-token audience bound to a single
// in-flight run. Runtime pods authenticate with this audience so a stolen
// launcher token cannot authorize API calls against other runs.
func TokenAudienceForRun(runID string) string {
	return GetTokenReviewAudience() + TokenAudienceRunPrefix + runID
}

func GetMLPipelineGRPCBackoffBaseDelay() string {
	return GetStringConfigWithDefault(MLPipelineGRPCBackoffBaseDelay, "")
}

func GetMLPipelineGRPCBackoffMultiplier() string {
	return GetStringConfigWithDefault(MLPipelineGRPCBackoffMultiplier, "")
}

func GetMLPipelineGRPCBackoffJitter() string {
	return GetStringConfigWithDefault(MLPipelineGRPCBackoffJitter, "")
}

func GetMLPipelineGRPCBackoffMaxDelay() string {
	return GetStringConfigWithDefault(MLPipelineGRPCBackoffMaxDelay, "")
}

func GetMLPipelineGRPCMinConnectTimeout() string {
	return GetStringConfigWithDefault(MLPipelineGRPCMinConnectTimeout, "")
}

// The runtime RPC getters return "" when unset so launcher pods keep the
// built-in defaults of kfpapi.RetryPolicyFromEnv.

func GetKFPRuntimeRPCAttemptTimeout() string {
	return GetStringConfigWithDefault(KFPRuntimeRPCAttemptTimeout, "")
}

func GetKFPRuntimeRPCTotalTimeout() string {
	return GetStringConfigWithDefault(KFPRuntimeRPCTotalTimeout, "")
}

func GetKFPRuntimeRPCMaxAttempts() string {
	return GetStringConfigWithDefault(KFPRuntimeRPCMaxAttempts, "")
}

func GetKFPRuntimeRPCInitialBackoff() string {
	return GetStringConfigWithDefault(KFPRuntimeRPCInitialBackoff, "")
}

func GetKFPRuntimeRPCMaxBackoff() string {
	return GetStringConfigWithDefault(KFPRuntimeRPCMaxBackoff, "")
}

func GetKFPRuntimeRPCWriteTimeout() string {
	return GetStringConfigWithDefault(KFPRuntimeRPCWriteTimeout, "")
}

// GetMetadataTLSEnabled returns whether metadata TLS is enabled.
// Keep this getter during the PR 1 extraction so packages that still depend on
// the MLMD runtime wiring continue to build until PR 2 removes those call sites.
func GetMetadataTLSEnabled() bool {
	return GetBoolConfigWithDefault(MetadataTLSEnabled, DefaultMetadataTLSEnabled)
}

// GetDBCredentialProviderRaw returns the switch as configured, without
// interpreting it. dbcreds.ParseEnabled does that, so an empty or malformed
// value -- which is what an absent ConfigMap key produces -- leaves the switch
// off rather than terminating the process, as GetBoolConfigWithDefault would.
func GetDBCredentialProviderRaw() string {
	return GetStringConfigWithDefault(DBCredentialProviderEnabled, strconv.FormatBool(DefaultDBCredentialProviderEnabled))
}

// GetDBCredentialProvider returns which provider supplies the credential.
//
// There is no default, because the name identifies a cloud: defaulting it would
// let an installation authenticate against the wrong one by omission.
func GetDBCredentialProvider() string {
	return GetStringConfigWithDefault(DBCredentialProvider, "")
}

// GetDBCredentialProviderSettings returns provider-specific settings as the raw
// JSON object the operator supplied. It is parsed by the credential provider
// that consumes it, not here.
func GetDBCredentialProviderSettings() string {
	return GetStringConfigWithDefault(DBCredentialProviderSettings, "")
}

// GetDBTLSCAPath returns the CA bundle used to verify the database server
// certificate. Empty leaves the connection unencrypted.
func GetDBTLSCAPath() string {
	return GetStringConfigWithDefault(DBTLSCAPath, "")
}

func GetCaBundleSecretName() string {
	return GetStringConfigWithDefault(CaBundleSecretName, "")
}

func GetCABundleKey() string {
	return GetStringConfigWithDefault(CaBundleKeyName, "")
}

func GetCaBundleConfigMapName() string {
	return GetStringConfigWithDefault(CaBundleConfigMapName, "")
}

func GetCompiledPipelineSpecPatch() string {
	return GetStringConfigWithDefault(CompiledPipelineSpecPatch, "{}")
}

func GetDefaultSecurityContextRunAsUser() string {
	return GetStringConfigWithDefault(DefaultSecurityContextRunAsUser, "")
}

func GetDefaultSecurityContextRunAsGroup() string {
	return GetStringConfigWithDefault(DefaultSecurityContextRunAsGroup, "")
}

func GetDefaultSecurityContextRunAsNonRoot() string {
	return GetStringConfigWithDefault(DefaultSecurityContextRunAsNonRoot, "")
}

func GetDefaultSecurityContextHostUsers() string {
	return GetStringConfigWithDefault(DefaultSecurityContextHostUsers, "")
}

// GetDefaultPVCStorageClass returns the administrator-configured default
// StorageClass for PVCs created by CreatePVC pipeline tasks. Empty means not
// configured, so omitted task storage classes fall back to Kubernetes
// defaulting.
func GetDefaultPVCStorageClass() string {
	return GetStringConfigWithDefault(DefaultPVCStorageClass, "")
}

func GetPluginLimitsConfig() (PluginLimitsConfig, error) {
	maxKeys, err := getPositiveIntConfigWithDefault(PluginMaxKeys, DefaultPluginMaxKeys)
	if err != nil {
		return PluginLimitsConfig{}, err
	}
	maxPayloadBytes, err := getPositiveIntConfigWithDefault(PluginMaxPayloadBytes, DefaultPluginMaxPayloadBytes)
	if err != nil {
		return PluginLimitsConfig{}, err
	}
	maxTotalPayloadBytes, err := getPositiveIntConfigWithDefault(PluginMaxTotalPayloadBytes, DefaultPluginMaxTotalPayloadBytes)
	if err != nil {
		return PluginLimitsConfig{}, err
	}
	maxNestingDepth, err := getPositiveIntConfigWithDefault(PluginMaxNestingDepth, DefaultPluginMaxNestingDepth)
	if err != nil {
		return PluginLimitsConfig{}, err
	}

	if maxTotalPayloadBytes < maxPayloadBytes {
		return PluginLimitsConfig{}, fmt.Errorf(
			"invalid plugin limits: %s (%d) must be >= %s (%d)",
			PluginMaxTotalPayloadBytes,
			maxTotalPayloadBytes,
			PluginMaxPayloadBytes,
			maxPayloadBytes,
		)
	}

	return PluginLimitsConfig{
		MaxKeys:              maxKeys,
		MaxPayloadBytes:      maxPayloadBytes,
		MaxTotalPayloadBytes: maxTotalPayloadBytes,
		MaxNestingDepth:      maxNestingDepth,
	}, nil
}

func GetRunsRetentionTime() time.Duration {
	return GetDurationConfigWithDefault(RunsRetentionTime, 0)
}

func GetArchivedRunsRetentionTime() time.Duration {
	return GetDurationConfigWithDefault(ArchivedRunsRetentionTime, 0)
}

func GetRunsGCInterval() time.Duration {
	garbageCollectionInterval := GetDurationConfigWithDefault(RunsGCInterval, 6*time.Hour)
	if garbageCollectionInterval <= 0 {
		return 6 * time.Hour
	}
	return garbageCollectionInterval
}

// GetRunsGCIndexBuildTimeout bounds each index build, independently of
// the short database metadata-lock timeout. Large tables may need hours.
func GetRunsGCIndexBuildTimeout() (time.Duration, error) {
	if !viper.IsSet(RunsGCIndexBuildTimeout) {
		return 12 * time.Hour, nil
	}
	value := strings.TrimSpace(viper.GetString(RunsGCIndexBuildTimeout))
	duration, err := time.ParseDuration(value)
	if err != nil || duration <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration (for example 12h); got %q", RunsGCIndexBuildTimeout, value)
	}
	return duration, nil
}

// GetRunsGCIndexPrepareOnly is strict: a typo must never enable deletion.
func GetRunsGCIndexPrepareOnly() (bool, error) {
	if !viper.IsSet(RunsGCIndexPrepareOnly) {
		return false, nil
	}
	value := strings.TrimSpace(viper.GetString(RunsGCIndexPrepareOnly))
	prepareOnly, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("%s must be a boolean; got %q", RunsGCIndexPrepareOnly, value)
	}
	return prepareOnly, nil
}

func ValidateRunsGCIndexConfig() error {
	if _, err := GetRunsGCIndexBuildTimeout(); err != nil {
		return err
	}
	_, err := GetRunsGCIndexPrepareOnly()
	return err
}

func GetRunsGCBatchSize() int {
	configuredBatchSize := GetIntConfigWithDefault(RunsGCBatchSize, 100)
	if configuredBatchSize <= 0 {
		return 100
	}
	// Upper bound: DeleteExpiredArchivedRuns uses batch UUIDs in IN-clauses
	// across 4 tables (run_metrics, tasks, resource_references, run_details).
	// MySQL/PostgreSQL bind parameter limit is 65535; 1000 per batch stays
	// well within that ceiling while remaining efficient.
	if configuredBatchSize > 1000 {
		return 1000
	}
	return configuredBatchSize
}

func ValidateServiceAccountAllowList(serviceAccount string) error {
	if serviceAccount == "" {
		return nil
	}
	defaultServiceAccount := GetStringConfigWithDefault(DefaultPipelineRunnerServiceAccountFlag, DefaultPipelineRunnerServiceAccount)
	if serviceAccount == defaultServiceAccount {
		return nil
	}

	allowedServiceAccounts := GetStringConfigWithDefault(AllowedServiceAccountsFlag, "")
	if allowedServiceAccounts == "" {
		return fmt.Errorf("service account %q is not allowed; contact your administrator to configure the allowed service accounts", serviceAccount)
	}
	for allowed := range strings.SplitSeq(allowedServiceAccounts, ",") {
		if strings.TrimSpace(allowed) == serviceAccount {
			return nil
		}
	}
	return fmt.Errorf("service account %q is not allowed; contact your administrator to configure the allowed service accounts", serviceAccount)
}

// GetServiceAccountAuthorizationMode validates the temporary migration mode.
// Empty configuration preserves enforcement, including on upgrades.
func GetServiceAccountAuthorizationMode() (string, error) {
	mode := GetStringConfigWithDefault(ServiceAccountAuthorizationMode, "enforce")
	switch mode {
	case "", "enforce":
		return "enforce", nil
	case "audit":
		return mode, nil
	default:
		return "", fmt.Errorf("%s must be enforce or audit", ServiceAccountAuthorizationMode)
	}
}
