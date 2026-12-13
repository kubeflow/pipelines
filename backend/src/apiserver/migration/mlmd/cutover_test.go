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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCutoverRequiresMaintenanceAndOrdersWriterFence(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "calls")
	t.Setenv("KFP_MLMD_MAINTENANCE_URL", "http://fixture.invalid")
	t.Setenv("KFP_MLMD_MAINTENANCE_CURL_CONFIG", "")
	t.Setenv("KFP_MLMD_SOURCE_RUN_NAMESPACE", "")
	programs := map[string]string{
		"sleep": "#!/bin/bash\nexit 0\n",
		"curl": `#!/bin/bash
if [[ -n "${KFP_TEST_REAL_CURL:-}" ]]; then exec "$KFP_TEST_REAL_CURL" "$@"; fi
method=""
for ((i=1; i<=$#; i++)); do
  j=$((i+1))
  case "${!i}" in
    --request) method="${!j}" ;;
    --output) output="${!j}" ;;
    --data) [[ "${!j}" == '{' ]] || exit 2 ;;
  esac
done
probe="$method ${!#}"
printf 'curl %s\n' "$probe" >> "$KFP_TEST_LOG"
if grep -q '^kubectl publish-offline-rule$' "$KFP_TEST_LOG"; then
  body='{"code":14,"message":"Service down while migration underway"}'
  status=503
  if [[ "$probe" == 'GET http://fixture.invalid/apis/v2/pipelines' ]]; then
    body="$KFP_TEST_CURL_BODY"
    status="$KFP_TEST_CURL_STATUS"
  fi
elif [[ "$method" == GET ]]; then
  body='{"runs":[]}'
  status=200
else
  body='{"code":3,"message":"Invalid request"}'
  status=400
fi
if [[ "$probe" == "${KFP_TEST_BYPASS_PROBE:-}" ]]; then status=400; fi
printf '%s\n' "$body" > "$output"
echo "$status"
`,
		"kubectl": `#!/bin/bash
if [[ " $* " == *" patch virtualservice.networking.istio.io ml-pipeline-ui "* ]]; then
  jq -e '.[0].op == "test" and .[0].value == "/pipeline" and .[1].op == "add" and .[1].value.name == "mlmd-maintenance"' <<< "${!#}" >/dev/null || exit 1
  echo 'kubectl publish-offline-rule' >> "$KFP_TEST_LOG"
  exit 0
fi
echo "kubectl $*" >> "$KFP_TEST_LOG"
if [[ " $* " == *" get virtualservice.networking.istio.io ml-pipeline-ui "* ]]; then
  prefix=/pipeline
  if [[ "${KFP_TEST_GATEWAY_RULE:-}" == changed-after-drain ]] && grep -Fq 'mlmd-migrate <validate>' "$KFP_TEST_LOG"; then
    prefix=/other
  fi
  jq --arg prefix "$prefix" --arg mode "${KFP_TEST_GATEWAY_RULE:-}" '
    (map(select(.op == "add"))[0].value) as $offline
    | {spec: {http: [if $mode == "offline-first" then $offline else {match:[{uri:{prefix:$prefix}}]} end],
      hosts:["fixture.invalid","alternate.fixture.invalid"]}}' \
    "$KFP_TEST_GATEWAY_PATCH"
fi
`,
		"mlmd-migrate": `#!/bin/bash
case "$1" in
  --wait-for-deployment-pods)
    echo "mlmd-migrate $*" >> "$KFP_TEST_LOG"
    ;;
  check-cutover-capacity|--drain-check|validate)
    {
      printf 'mlmd-migrate'
      printf ' <%s>' "$@"
      printf '\n'
    } >> "$KFP_TEST_LOG"
    ;;
  *)
    echo "mlmd-migrate $1" >> "$KFP_TEST_LOG"
    ;;
esac
if [[ "$1" == "--check-release-eligibility" && "$KFP_TEST_RELEASE_HELD" == "true" ]]; then
  echo 'production MLMD migration is disabled' >&2
  exit 1
fi
if [[ "$1" == "check-cutover-capacity" ]]; then
  if [[ "${KFP_TEST_FAIL_CAPACITY:-}" == true ]]; then
    echo 'supply disk measurements or pass --skip-capacity-check' >&2
    exit 1
  fi
  echo '{"available_bytes":100,"mlmd_database_bytes":10}'
  exit 0
fi
if [[ "$1" == "validate" && "$KFP_TEST_FAIL_VALIDATE" == "true" ]]; then exit 1; fi
if [[ "$1" == "--drain-check" && "${KFP_TEST_ACTIVE_DRAIN:-}" == true ]] &&
    [[ "$(grep -Fc 'mlmd-migrate <--drain-check>' "$KFP_TEST_LOG")" == 1 ]]; then
  echo 'Workflow is not terminal' >&2
  exit 1
fi
echo '{"status":"ok"}'
`,
	}
	for name, source := range programs {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(source), 0700))
	}
	run := func(code, body string, failValidation, releaseHeld string, args ...string) (string, error) {
		command := exec.Command("bash", append([]string{"cutover.sh"}, args...)...)
		command.Env = append(os.Environ(),
			"PATH="+dir+":"+os.Getenv("PATH"),
			"KFP_TEST_CURL_STATUS="+code,
			"KFP_TEST_CURL_BODY="+body,
			"KFP_TEST_FAIL_VALIDATE="+failValidation,
			"KFP_TEST_RELEASE_HELD="+releaseHeld,
			"KFP_TEST_LOG="+logFile,
			"KFP_TEST_GATEWAY_PATCH=../../../../../manifests/kustomize/components/mlmd-maintenance/istio-rest-patch.json",
			"KFP_MLMD_MYSQL_DSN=fixture-dsn",
		)
		output, err := command.CombinedOutput()
		return string(output), err
	}
	const maintenanceBody = `{"code":14,"message":"Service down while migration underway"}`
	output, err := run("503", maintenanceBody, "false", "true")
	require.Error(t, err)
	require.Contains(t, output, "production MLMD migration is disabled")
	log, err := os.ReadFile(logFile)
	require.NoError(t, err)
	require.Equal(t, "mlmd-migrate --check-release-eligibility\n", string(log))
	require.NoError(t, os.Truncate(logFile, 0))
	t.Run("multi-user legacy ListRuns requires an authorized namespace", func(t *testing.T) {
		curl, err := exec.LookPath("curl")
		require.NoError(t, err)
		t.Setenv("KFP_TEST_REAL_CURL", curl)
		t.Setenv("KFP_TEST_FAIL_CAPACITY", "true")

		const profile = "tenant-profile"
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/apis/v2beta1/runs" {
				http.NotFound(w, r)
				return
			}
			namespace := r.URL.Query().Get("namespace")
			switch {
			case namespace == "":
				http.Error(w, "a run cannot have an empty namespace in multi-user mode", http.StatusBadRequest)
			case namespace != profile || r.Header.Get("Authorization") != "Bearer profile-fixture":
				http.Error(w, "outside the credential's namespace", http.StatusForbidden)
			default:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"runs":[]}`))
			}
		}))
		defer server.Close()
		t.Setenv("KFP_MLMD_MAINTENANCE_URL", server.URL)
		config := filepath.Join(dir, "gateway-curl.conf")
		require.NoError(t, os.WriteFile(config, []byte("header = \"Authorization: Bearer profile-fixture\"\n"), 0600))
		t.Setenv("KFP_MLMD_MAINTENANCE_CURL_CONFIG", config)
		for _, test := range []struct {
			name, namespace string
			authorized      bool
		}{
			{name: "missing namespace"},
			{name: "unauthorized namespace", namespace: "other-profile"},
			{name: "query delimiters stay in namespace", namespace: profile + "&namespace=" + profile},
			{name: "authorized namespace", namespace: profile, authorized: true},
		} {
			t.Run(test.name, func(t *testing.T) {
				t.Setenv("KFP_MLMD_SOURCE_RUN_NAMESPACE", test.namespace)
				output, err := run("503", maintenanceBody, "false", "false")
				require.Error(t, err, output)
				if test.authorized {
					require.Contains(t, output, "supply disk measurements or pass --skip-capacity-check")
				} else {
					require.Contains(t, output, "Public API is not returning HTTP 200")
				}
				log, err := os.ReadFile(logFile)
				require.NoError(t, err)
				require.NotContains(t, string(log), " scale ")
				require.NoError(t, os.Truncate(logFile, 0))
			})
		}
	})
	t.Run("capacity refused before workload changes", func(t *testing.T) {
		t.Setenv("KFP_TEST_FAIL_CAPACITY", "true")
		output, runErr := run("503", maintenanceBody, "false", "false")
		require.Error(t, runErr, output)
		require.Contains(t, output, "supply disk measurements or pass --skip-capacity-check")
		log, err := os.ReadFile(logFile)
		require.NoError(t, err)
		require.NotContains(t, string(log), " scale ")
		require.NotContains(t, string(log), "publish-offline-rule")
		require.NoError(t, os.Truncate(logFile, 0))
	})
	t.Run("offline rule already installed", func(t *testing.T) {
		t.Setenv("KFP_TEST_GATEWAY_RULE", "offline-first")
		output, err := run("503", maintenanceBody, "false", "false")
		require.Error(t, err)
		require.Contains(t, output, "Cannot verify the normal Istio route")
		log, err := os.ReadFile(logFile)
		require.NoError(t, err)
		require.NotContains(t, string(log), " scale ")
		require.NoError(t, os.Truncate(logFile, 0))
	})
	for _, test := range []struct {
		name, alternate, logs, bypass, wantError string
	}{
		{"unbound alternate host", "http://unbound.fixture.invalid/pipeline", "false", "", "Cannot verify the normal Istio route"},
		{"unavailable alternate host during drain", "http://alternate.fixture.invalid/pipeline", "false", "GET http://alternate.fixture.invalid/pipeline/apis/v2beta1/runs", "at http://alternate.fixture.invalid/pipeline"},
		{"UI logs bypass offline", "", "true", "GET http://fixture.invalid/k8s/pod/logs", "GET /k8s/pod/logs"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("KFP_MLMD_MAINTENANCE_ALTERNATE_URLS", test.alternate)
			t.Setenv("KFP_MLMD_MAINTENANCE_API_LOGS", test.logs)
			t.Setenv("KFP_TEST_BYPASS_PROBE", test.bypass)
			output, err := run("503", maintenanceBody, "false", "false")
			require.Error(t, err)
			require.Contains(t, output, test.wantError)
			log, err := os.ReadFile(logFile)
			require.NoError(t, err)
			if test.logs == "true" {
				require.Contains(t, string(log), "publish-offline-rule")
			} else {
				require.NotContains(t, string(log), " scale ")
			}
			require.NoError(t, os.Truncate(logFile, 0))
		})
	}
	const legacyListRuns = "GET http://fixture.invalid/apis/v2beta1/runs"
	for _, test := range []struct {
		name, status, body, bypassProbe, rejectedRoute string
		offline                                        bool
	}{
		{"wrong offline HTTP status", "200", maintenanceBody, "", "GET /apis/v2/pipelines", true},
		{"generic offline 503", "503", "down for maintenance", "", "GET /apis/v2/pipelines", true},
		{"wrong offline status code", "503", `{"code":13,"message":"Service down while migration underway"}`, "", "GET /apis/v2/pipelines", true},
		{"wrong offline message", "503", `{"code":14,"message":"another reason"}`, "", "GET /apis/v2/pipelines", true},
		{"read failure during drain", "503", maintenanceBody, legacyListRuns, "GET /apis/v2beta1/runs", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("KFP_TEST_BYPASS_PROBE", test.bypassProbe)
			output, err := run(test.status, test.body, "false", "false")
			require.Error(t, err)
			require.Contains(t, output, "expected JSON for "+test.rejectedRoute)
			log, err := os.ReadFile(logFile)
			require.NoError(t, err)
			if test.offline {
				require.Contains(t, string(log), "publish-offline-rule")
			} else {
				require.NotContains(t, string(log), " scale ")
			}
			require.NoError(t, os.Truncate(logFile, 0))
		})
	}
	deploymentArgs := []string{"--recurring-deployment", "stage-ml-pipeline-scheduledworkflow", "--deployment=stage-ml-pipeline"}
	const deploymentFlags = " <--namespace=kubeflow> <--deployment=stage-ml-pipeline> <--recurring-deployment=stage-ml-pipeline-scheduledworkflow>"
	t.Run("gateway changed during drain", func(t *testing.T) {
		t.Setenv("KFP_TEST_GATEWAY_RULE", "changed-after-drain")
		output, err := run("503", maintenanceBody, "false", "false", deploymentArgs...)
		require.Error(t, err)
		require.Contains(t, output, "Cannot verify the normal Istio route")
		log, err := os.ReadFile(logFile)
		require.NoError(t, err)
		require.Contains(t, string(log), "mlmd-migrate <validate>"+deploymentFlags+"\n")
		require.NotContains(t, string(log), "scale deployment/stage-ml-pipeline --replicas=0")
		require.NoError(t, os.Truncate(logFile, 0))
	})
	output, err = run("503", maintenanceBody, "true", "false", deploymentArgs...)
	require.Error(t, err, output)
	log, err = os.ReadFile(logFile)
	require.NoError(t, err)
	require.Contains(t, string(log), "mlmd-migrate <validate>"+deploymentFlags+"\n")
	require.NotContains(t, string(log), "scale deployment/stage-ml-pipeline --replicas=0")
	require.NoError(t, os.Truncate(logFile, 0))
	t.Setenv("KFP_TEST_ACTIVE_DRAIN", "true")
	t.Setenv("KFP_MLMD_SOURCE_RUN_NAMESPACE", "tenant-profile")
	output, err = run("503", maintenanceBody, "false", "false", append(deploymentArgs, "--mysql-dsn-file", "path with spaces")...)
	require.NoError(t, err, output)
	require.Contains(t, output, "establish the database writer fence")
	log, err = os.ReadFile(logFile)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(log)), "\n")
	const passthroughFlags = " <--mysql-dsn-file> <path with spaces>"
	var beforeShutdown, afterShutdown, commands []string
	const oldAPIStopped = "mlmd-migrate --wait-for-deployment-pods --namespace=kubeflow --deployment=stage-ml-pipeline"
	stopped := false
	for _, line := range lines {
		if probe, ok := strings.CutPrefix(line, "curl "); ok {
			if stopped {
				afterShutdown = append(afterShutdown, probe)
			} else {
				beforeShutdown = append(beforeShutdown, probe)
			}
			continue
		}
		commands = append(commands, line)
		stopped = stopped || line == oldAPIStopped
	}
	allProbes := maintenanceHTTPProbes(t)
	require.Equal(t, []string{legacyListRuns + "?namespace=tenant-profile"}, beforeShutdown)
	require.ElementsMatch(t, append(allProbes, legacyListRuns), afterShutdown)
	const checkGateway = "kubectl --request-timeout=30s -n kubeflow get virtualservice.networking.istio.io ml-pipeline-ui -o json"
	require.Equal(t, []string{
		"mlmd-migrate --check-release-eligibility",
		checkGateway,
		"mlmd-migrate <check-cutover-capacity>" + deploymentFlags + passthroughFlags,
		"kubectl -n kubeflow scale deployment/stage-ml-pipeline-scheduledworkflow --replicas=0",
		"mlmd-migrate --wait-for-deployment-pods --namespace=kubeflow --deployment=stage-ml-pipeline-scheduledworkflow",
		"mlmd-migrate <--drain-check>" + deploymentFlags + passthroughFlags,
		"mlmd-migrate <--drain-check>" + deploymentFlags + passthroughFlags,
		"mlmd-migrate <validate>" + deploymentFlags + passthroughFlags,
		checkGateway,
		"kubectl -n kubeflow scale deployment/stage-ml-pipeline --replicas=0",
		oldAPIStopped,
		"kubectl publish-offline-rule",
	}, commands)
}

func maintenanceHTTPProbes(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile("../../../../api/v2/swagger/kfp_api_single_file.swagger.json")
	require.NoError(t, err)
	var swagger struct {
		Paths map[string]map[string]json.RawMessage
	}
	require.NoError(t, json.Unmarshal(data, &swagger))
	routes := make(map[string]struct{})
	parameters := regexp.MustCompile(`\{[^}]+\}`)
	addRoute := func(method, path string) {
		path = parameters.ReplaceAllString(path, "00000000-0000-0000-0000-000000000000")
		routes[method+" http://fixture.invalid"+path] = struct{}{}
		if suffix, ok := strings.CutPrefix(path, "/apis/v2/"); ok {
			routes[method+" http://fixture.invalid/apis/v2beta1/"+suffix] = struct{}{}
		}
	}
	for path, operations := range swagger.Paths {
		for method := range operations {
			if method != "parameters" && !strings.HasPrefix(method, "x-") {
				addRoute(strings.ToUpper(method), path)
			}
		}
	}
	data, err = os.ReadFile("maintenance-http-routes.txt")
	require.NoError(t, err)
	for _, line := range strings.Split(string(data), "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			method, path, ok := strings.Cut(line, " ")
			require.True(t, ok, "invalid maintenance route %q", line)
			addRoute(method, path)
		}
	}
	probes := make([]string, 0, len(routes))
	for probe := range routes {
		probes = append(probes, probe)
	}
	return probes
}

func TestMaintenanceHTTPRoutesRejectInvalidInventory(t *testing.T) {
	const swagger = `{"paths":{"/apis/v2/runs":{"get":{}}}}`
	for _, test := range []struct {
		name, swagger, supplemental, wantError string
	}{
		{"empty Swagger", `{"paths":{}}`, "GET /apis/v1beta1/runs", "Swagger contains no HTTP operations"},
		{"malformed supplemental row", swagger, "GET /apis/v1beta1/runs\nDELETE", "Invalid supplemental route: DELETE"},
		{"unmatched route parameter", swagger, "GET /apis/v1beta1/runs/{id", "Invalid maintenance probe path"},
		{"unsupported method", `{"paths":{"/apis/v2/runs":{"head":{}}}}`, "GET /apis/v1beta1/runs", "Unsupported maintenance probe method: HEAD"},
	} {
		t.Run(test.name, func(t *testing.T) {
			command := exec.Command("jq", "-er", "--arg", "supplemental", test.supplemental, "-f", "maintenance-http-routes.jq")
			command.Stdin = strings.NewReader(test.swagger)
			output, err := command.Output()
			var exitError *exec.ExitError
			require.ErrorAs(t, err, &exitError)
			require.Empty(t, output)
			require.Contains(t, string(exitError.Stderr), test.wantError)
		})
	}
}
