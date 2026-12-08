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

package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/golang/glog"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// With the KFP-owned runtime (KEP-15214) the API server has no Kubernetes,
// Argo Workflows or scheduled-workflow clients. Every API method is classified
// below. A method that is not known to work without those clients is rejected
// before its handler runs, so an operation that has not been ported fails with
// an explanation instead of dereferencing a missing client.

const (
	recurringRunsUnsupported = "The scheduled-workflow controller is not enabled."
	argoOnly                 = "This operation applies to Argo Workflows deployments only."
	notPortedYet             = "The KFP runtime does not implement this operation yet."
)

// kfpRuntimeMethods lists the "Service/Method" names that work without
// Kubernetes.
var kfpRuntimeMethods = map[string]bool{
	"ArtifactService/CreateArtifact":           true,
	"ArtifactService/CreateArtifactsBulk":      true,
	"ArtifactService/CreateArtifactTask":       true,
	"ArtifactService/CreateArtifactTasksBulk":  true,
	"ArtifactService/GetArtifact":              true,
	"ArtifactService/ListArtifacts":            true,
	"ArtifactService/ListArtifactTasks":        true,
	"AuthService/Authorize":                    true,
	"ExperimentService/ArchiveExperiment":      true,
	"ExperimentService/CreateExperiment":       true,
	"ExperimentService/DeleteExperiment":       true,
	"ExperimentService/GetExperiment":          true,
	"ExperimentService/ListExperiments":        true,
	"ExperimentService/UnarchiveExperiment":    true,
	"PipelineService/CreatePipeline":           true,
	"PipelineService/CreatePipelineAndVersion": true,
	"PipelineService/CreatePipelineVersion":    true,
	"PipelineService/DeletePipeline":           true,
	"PipelineService/DeletePipelineVersion":    true,
	"PipelineService/GetPipeline":              true,
	"PipelineService/GetPipelineByName":        true,
	"PipelineService/GetPipelineVersion":       true,
	"PipelineService/ListPipelines":            true,
	"PipelineService/ListPipelineVersions":     true,
	"PipelineService/UpdatePipeline":           true,
	"PipelineService/UpdatePipelineVersion":    true,
	// Reads return what the database holds, which is nothing: no recurring
	// run can be created.
	"RecurringRunService/GetRecurringRun":   true,
	"RecurringRunService/ListRecurringRuns": true,
	"RunService/ArchiveRun":                 true,
	"RunService/CreateTask":                 true,
	"RunService/FindCachedTask":             true,
	"RunService/GetRun":                     true,
	"RunService/GetTask":                    true,
	"RunService/ListRuns":                   true,
	"RunService/ListTasks":                  true,
	"RunService/UnarchiveRun":               true,
	"RunService/UpdateTask":                 true,
	"RunService/UpdateTasksBulk":            true,
}

// kfpRuntimeUnsupportedMethods maps each rejected "Service/Method" to the
// reason returned to the caller.
var kfpRuntimeUnsupportedMethods = map[string]string{
	"RecurringRunService/CreateRecurringRun":  recurringRunsUnsupported,
	"RecurringRunService/DeleteRecurringRun":  recurringRunsUnsupported,
	"RecurringRunService/DisableRecurringRun": recurringRunsUnsupported,
	"RecurringRunService/EnableRecurringRun":  recurringRunsUnsupported,
	"ReportService/ReportScheduledWorkflow":   argoOnly,
	"ReportService/ReportWorkflow":            argoOnly,
	"RunService/CreateRun":                    notPortedYet,
	"RunService/DeleteRun":                    notPortedYet,
	"RunService/RetryRun":                     notPortedYet,
	"RunService/TerminateRun":                 notPortedYet,
}

// serviceMethod reduces "/package.Service/Method" to "Service/Method", so the
// canonical and legacy API packages classify alike.
func serviceMethod(fullMethod string) string {
	qualified := strings.TrimPrefix(fullMethod, "/")
	service, method, _ := strings.Cut(qualified, "/")
	if lastDot := strings.LastIndex(service, "."); lastDot >= 0 {
		service = service[lastDot+1:]
	}
	return service + "/" + method
}

// kfpRuntimeRejection returns why a method is rejected under the KFP runtime,
// or "" when it is supported. Unclassified methods are rejected.
func kfpRuntimeRejection(fullMethod string) string {
	name := serviceMethod(fullMethod)
	if kfpRuntimeMethods[name] {
		return ""
	}
	if reason, ok := kfpRuntimeUnsupportedMethods[name]; ok {
		return reason
	}
	return notPortedYet
}

func kfpRuntimeMessage(operation, reason string) string {
	return fmt.Sprintf("%s is not available on this deployment, which runs pipelines on the KFP runtime (%s=%s). %s",
		operation, common.RuntimeExecutor, common.GetRuntimeExecutor(), reason)
}

// kfpRuntimeInterceptor rejects methods that need Kubernetes.
func kfpRuntimeInterceptor(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
	if reason := kfpRuntimeRejection(info.FullMethod); reason != "" {
		glog.Infof("%v rejected: %s", info.FullMethod, reason)
		return nil, status.Error(codes.Unimplemented, kfpRuntimeMessage(serviceMethod(info.FullMethod), reason))
	}
	return handler(ctx, req)
}

// kfpRuntimeUnsupportedRoute rejects an HTTP-only route that needs Kubernetes.
func kfpRuntimeUnsupportedRoute(operation, reason string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, kfpRuntimeMessage(operation, reason), http.StatusNotImplemented)
	}
}

// capability advertises whether a feature is available on this deployment.
type capability struct {
	Supported bool `json:"supported"`
	// Reason explains an unsupported feature to the user.
	Reason string `json:"reason,omitempty"`
}

// deploymentCapabilities is reported by the health endpoint so that clients
// disable unsupported actions instead of inferring them from the deployment
// type. Discovery does not replace enforcement by the API.
func deploymentCapabilities() map[string]capability {
	recurringRuns := capability{Supported: true}
	if common.UsesKFPRuntime() {
		recurringRuns = capability{Reason: recurringRunsUnsupported}
	}
	return map[string]capability{"recurring_runs": recurringRuns}
}
