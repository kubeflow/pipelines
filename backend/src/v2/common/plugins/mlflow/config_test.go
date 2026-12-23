package mlflow

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/golang/glog"
	apiV2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	commonplugins "github.com/kubeflow/pipelines/backend/src/common/plugins"
	commonmlflow "github.com/kubeflow/pipelines/backend/src/common/plugins/mlflow"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setRuntimeCfg(runtimeCfg commonmlflow.MLflowRuntimeConfig) {
	data, err := json.Marshal(runtimeCfg)
	if err != nil {
		glog.Fatalf("Failed to marshal MLflow runtime config: %v", err)
	}
	viper.Set(commonmlflow.EnvMLflowConfig, string(data))
}

func TestParseKfpMLflowRuntimeConfig_CABundlePathPreserved(t *testing.T) {
	cfg := commonmlflow.MLflowRuntimeConfig{
		Endpoint:     "http://localhost",
		ParentRunID:  "test-parent-run-id",
		ExperimentID: "test-exp",
		AuthType:     "kubernetes",
		Timeout:      "10s",
		TLS: &commonplugins.TLSConfig{
			CABundlePath: "/kfp/certs/ca.crt",
		},
	}

	setRuntimeCfg(cfg)
	runtimeCfg, err := ParseKfpMLflowRuntimeConfig()

	require.NoError(t, err)
	require.NotNil(t, runtimeCfg)
	require.NotNil(t, runtimeCfg.TLS)
	assert.Equal(t, "/kfp/certs/ca.crt", runtimeCfg.TLS.CABundlePath)
}

func TestParseKfpMLflowRuntimeConfig_CABundlePathAndInsecureSkipVerify(t *testing.T) {
	cfg := commonmlflow.MLflowRuntimeConfig{
		Endpoint:           "http://localhost",
		ParentRunID:        "test-parent-run-id",
		ExperimentID:       "test-exp",
		AuthType:           "kubernetes",
		Timeout:            "10s",
		InsecureSkipVerify: true,
		TLS: &commonplugins.TLSConfig{
			CABundlePath: "/kfp/certs/ca.crt",
		},
	}

	setRuntimeCfg(cfg)
	runtimeCfg, err := ParseKfpMLflowRuntimeConfig()

	require.NoError(t, err)
	require.NotNil(t, runtimeCfg)
	require.NotNil(t, runtimeCfg.TLS)
	assert.Equal(t, "/kfp/certs/ca.crt", runtimeCfg.TLS.CABundlePath)
	assert.True(t, runtimeCfg.TLS.InsecureSkipVerify)
}

func TestTaskStateToMLflowTerminalStatus(t *testing.T) {
	status, err := TaskStateToMLflowTerminalStatus(apiV2.PipelineTask_SUCCEEDED)
	require.NoError(t, err)
	assert.Equal(t, "FINISHED", status)

	status, err = TaskStateToMLflowTerminalStatus(apiV2.PipelineTask_CACHED)
	require.NoError(t, err)
	assert.Equal(t, "FINISHED", status)

	status, err = TaskStateToMLflowTerminalStatus(apiV2.PipelineTask_SKIPPED)
	require.NoError(t, err)
	assert.Equal(t, "FINISHED", status)

	status, err = TaskStateToMLflowTerminalStatus(apiV2.PipelineTask_FAILED)
	require.NoError(t, err)
	assert.Equal(t, "FAILED", status)

	_, err = TaskStateToMLflowTerminalStatus(apiV2.PipelineTask_RUNNING)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported task state")

	_, err = TaskStateToMLflowTerminalStatus(apiV2.PipelineTask_RUNTIME_STATE_UNSPECIFIED)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported task state")
}

func TestParseKfpMLflowRuntimeConfig_Success(t *testing.T) {
	cfg := commonmlflow.MLflowRuntimeConfig{
		Endpoint:     "http://localhost",
		ParentRunID:  "test-parent-run-id",
		ExperimentID: "test-exp",
		AuthType:     "kubernetes",
		Timeout:      "10s",
	}
	expectedCfg := &commonmlflow.MLflowRuntimeConfig{
		Endpoint:           "http://localhost",
		WorkspacesEnabled:  false,
		Workspace:          "",
		ParentRunID:        "test-parent-run-id",
		ExperimentID:       "test-exp",
		AuthType:           "kubernetes",
		Timeout:            "10s",
		InsecureSkipVerify: false,
		InjectUserEnvVars:  false,
		TLS: &commonplugins.TLSConfig{
			InsecureSkipVerify: false,
		},
	}

	setRuntimeCfg(cfg)
	runtimeCfg, err := ParseKfpMLflowRuntimeConfig()

	assert.NotNil(t, runtimeCfg)
	assert.Equal(t, expectedCfg, runtimeCfg)
	assert.NoError(t, err)
}

func TestParseKfpMLflowRuntimeConfig_NoEnvVar_Failure(t *testing.T) {
	viper.Set(commonmlflow.EnvMLflowConfig, "")

	runtimeCfg, err := ParseKfpMLflowRuntimeConfig()

	assert.Nil(t, runtimeCfg)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "KFP_MLFLOW_CONFIG env var not set")

}

func TestParseKfpMLflowRuntimeConfig_InvalidEnvVar_Failure(t *testing.T) {
	viper.Set(commonmlflow.EnvMLflowConfig, "invalid-formatting.")

	runtimeCfg, err := ParseKfpMLflowRuntimeConfig()

	assert.Nil(t, runtimeCfg)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "failed to unmarshal KFP_MLFLOW_CONFIG")
}

func TestParseKfpMLflowRuntimeConfig_MissingEndpoint_Failure(t *testing.T) {
	cfg := commonmlflow.MLflowRuntimeConfig{
		ParentRunID:  "test-parent-run-id",
		ExperimentID: "test-exp",
		AuthType:     "invalid-auth-type",
		Timeout:      "10s",
	}
	setRuntimeCfg(cfg)
	runtimeCfg, err := ParseKfpMLflowRuntimeConfig()

	assert.Nil(t, runtimeCfg)
	assert.Error(t, err)
	assert.Equal(t, "missing one or more of the following required fields in KFP_MLFLOW_CONFIG: Endpoint", err.Error())
}

func TestParseKfpMLflowRuntimeConfig_MissingParentRunId_Failure(t *testing.T) {
	cfg := commonmlflow.MLflowRuntimeConfig{
		Endpoint:     "http://localhost",
		ExperimentID: "test-exp",
		AuthType:     "invalid-auth-type",
		Timeout:      "10s",
	}
	setRuntimeCfg(cfg)
	runtimeCfg, err := ParseKfpMLflowRuntimeConfig()

	assert.Nil(t, runtimeCfg)
	assert.Error(t, err)
	assert.Equal(t, "missing one or more of the following required fields in KFP_MLFLOW_CONFIG: ParentRunID", err.Error())
}

func TestParseKfpMLflowRuntimeConfig_MissingExperimentId_Failure(t *testing.T) {
	cfg := commonmlflow.MLflowRuntimeConfig{
		Endpoint:    "http://localhost",
		ParentRunID: "test-parent-run-id",
		AuthType:    "invalid-auth-type",
		Timeout:     "10s",
	}
	setRuntimeCfg(cfg)
	runtimeCfg, err := ParseKfpMLflowRuntimeConfig()

	assert.Nil(t, runtimeCfg)
	assert.Error(t, err)
	assert.Equal(t, "missing one or more of the following required fields in KFP_MLFLOW_CONFIG: ExperimentID", err.Error())
}

func TestParseKfpMLflowRuntimeConfig_MissingAuthType_Failure(t *testing.T) {
	cfg := commonmlflow.MLflowRuntimeConfig{
		Endpoint:     "http://localhost",
		ParentRunID:  "test-parent-run-id",
		ExperimentID: "test-exp",
		Timeout:      "10s",
	}
	setRuntimeCfg(cfg)
	runtimeCfg, err := ParseKfpMLflowRuntimeConfig()

	assert.Nil(t, runtimeCfg)
	assert.Error(t, err)
	assert.Equal(t, "missing one or more of the following required fields in KFP_MLFLOW_CONFIG: AuthType", err.Error())
}

func TestParseKfpMLflowRuntimeConfig_MissingTimeout_Failure(t *testing.T) {
	cfg := commonmlflow.MLflowRuntimeConfig{
		Endpoint:     "http://localhost",
		ParentRunID:  "test-parent-run-id",
		ExperimentID: "test-exp",
		AuthType:     "kubernetes",
	}
	setRuntimeCfg(cfg)
	runtimeCfg, err := ParseKfpMLflowRuntimeConfig()

	assert.Nil(t, runtimeCfg)
	assert.Error(t, err)
	assert.Equal(t, "missing one or more of the following required fields in KFP_MLFLOW_CONFIG: Timeout", err.Error())
}

func TestParseKfpMLflowRuntimeConfig_InvalidAuthType_Failure(t *testing.T) {
	cfg := commonmlflow.MLflowRuntimeConfig{
		Endpoint:     "http://localhost",
		ParentRunID:  "test-parent-run-id",
		ExperimentID: "test-exp",
		AuthType:     "invalid-auth-type",
		Timeout:      "10s",
	}
	setRuntimeCfg(cfg)
	runtimeCfg, err := ParseKfpMLflowRuntimeConfig()

	assert.Nil(t, runtimeCfg)
	assert.Error(t, err)
	assert.Equal(t, "unsupported auth type: invalid-auth-type", err.Error())
}

// TestBuildMLflowTaskRequestContext_CABundlePath_TrustsCA pins the seam from
// the parsed runtime config through client construction: dropping the TLS
// section in BuildMLflowTaskRequestContext must break the TLS handshake.
func TestBuildMLflowTaskRequestContext_CABundlePath_TrustsCA(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	caTemplate := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-mlflow-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, &caTemplate, &caTemplate, &key.PublicKey, key)
	require.NoError(t, err)
	caPath := filepath.Join(t.TempDir(), "ca.crt")
	require.NoError(t, os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600))

	leafKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	caCert, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)
	leafTemplate := x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "test-mlflow-server"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, &leafTemplate, caCert, &leafKey.PublicKey, key)
	require.NoError(t, err)

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/2.0/mlflow/experiments/get-by-name":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"experiment":{"experiment_id":"exp-42","name":"Default"}}`))
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{{
		Certificate: [][]byte{leafDER},
		PrivateKey:  leafKey,
	}}}
	server.StartTLS()
	defer server.Close()

	for _, name := range []string{commonmlflow.EnvMLflowTrackingToken, commonmlflow.EnvMLflowTrackingUsername, commonmlflow.EnvMLflowTrackingPassword} {
		require.NoError(t, os.Unsetenv(name))
	}
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, os.WriteFile(kubeconfig, []byte(`apiVersion: v1
kind: Config
clusters:
- name: test
  cluster:
    server: https://localhost
contexts:
- name: test
  context:
    cluster: test
    user: test
current-context: test
users:
- name: test
  user:
    token: service-account-token
`), 0o600))
	t.Setenv("KUBECONFIG", kubeconfig)

	runtimeCfg := commonmlflow.MLflowRuntimeConfig{
		Endpoint:     server.URL,
		ParentRunID:  "test-parent-run-id",
		ExperimentID: "exp-42",
		AuthType:     commonmlflow.AuthTypeKubernetes,
		Timeout:      "10s",
		TLS: &commonplugins.TLSConfig{
			CABundlePath: caPath,
		},
	}

	requestCtx, err := BuildMLflowTaskRequestContext(context.Background(), runtimeCfg)
	require.NoError(t, err)
	require.NotNil(t, requestCtx)

	experiment, err := requestCtx.Client.GetExperimentByName(context.Background(), "Default")
	require.NoError(t, err, "task request context client must trust the propagated CA bundle")
	assert.Equal(t, "exp-42", experiment.ID)
}
