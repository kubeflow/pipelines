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

package driver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/golang/glog"
	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/auth"
	"github.com/kubeflow/pipelines/backend/src/v2/apiclient/kfpapi"
	"github.com/kubeflow/pipelines/backend/src/v2/cacheutils"
	"github.com/kubeflow/pipelines/backend/src/v2/driver/common"
	"google.golang.org/grpc/metadata"
)

// getFingerPrint generates a fingerprint for caching. The PVC names are included in the fingerprint since it's assumed
// PVCs have side effects (e.g. files written for tasks later on in the run) on the execution. If the PVC names are
// different, the execution shouldn't be reused for the cache.
// An engine that names its execution environment has it included as well: a result is reused only where it was computed.
// If a custom cache key is set, all automatic inputs, image, command, arguments, env, PVC names and the execution
// environment are ignored.
// Instead, the custom key is combined with the component name (to avoid cross-component cache collisions) and hashed.
func getFingerPrint(opts common.Options, executorInput *pipelinespec.ExecutorInput, pvcNames []string) (string, error) {
	if opts.Task.GetCachingOptions() != nil && opts.Task.GetCachingOptions().GetCacheKey() != "" {
		hash := sha256.New()
		if componentRef := opts.Task.GetComponentRef(); componentRef != nil && componentRef.GetName() != "" {
			hash.Write([]byte(componentRef.GetName()))
			hash.Write([]byte{0})
		}
		hash.Write([]byte(opts.Task.GetCachingOptions().GetCacheKey()))
		return hex.EncodeToString(hash.Sum(nil)), nil
	}
	fingerPrint, err := cacheutils.AutomaticFingerprint(executorInput, opts.Component.GetOutputDefinitions(), opts.Container, pvcNames, &opts.PipelineName)
	if err != nil || opts.ExecutionEnvironment == "" {
		return fingerPrint, err
	}
	// The same image, command and inputs do not compute the same thing in
	// another execution environment: see Options.ExecutionEnvironment.
	hash := sha256.New()
	hash.Write([]byte(fingerPrint))
	hash.Write([]byte{0})
	hash.Write([]byte(opts.ExecutionEnvironment))
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// getFingerPrintsAndID computes the cache fingerprint for the current task and,
// when caching is enabled, returns the first successful PipelineTask in the
// same namespace whose stored fingerprint matches.
//
// A cache hit requires the task to resolve to the same effective execution
// shape: the same resolved inputs and declared outputs, the same output
// parameter types, the same user container image, command/args and env in
// order, and the same referenced PVC names and subPaths. If caching is
// disabled, the task will not run, or the task opts out of caching, this
// returns no fingerprint and no match. When multiple successful tasks share the fingerprint, the first
// match found is reused.
func getFingerPrintsAndID(
	ctx context.Context,
	execution *Execution,
	kfpAPI kfpapi.API,
	opts *common.Options,
	pvcNames []string) (fingerprint string, task *apiv2.PipelineTask, err error) {

	if opts.CacheDisabled || !execution.WillTrigger() || !opts.Task.GetCachingOptions().GetEnableCache() {
		return "", nil, nil
	}

	glog.Infof("Task {%s} enables cache", opts.Task.GetTaskInfo().GetName())
	fingerPrint, err := getFingerPrint(*opts, execution.ExecutorInput, pvcNames)
	if err != nil {
		return "", nil, fmt.Errorf("failure while getting fingerPrint: %w", err)
	}

	if opts.Run != nil && opts.Run.GetRunId() != "" {
		// Bind this namespace-scoped cache lookup to the in-flight run so the
		// API server can TokenReview the run-scoped projected token.
		ctx = metadata.AppendToOutgoingContext(ctx, auth.BoundRunIDMetadataKey, opts.Run.GetRunId())
	}
	cachedTaskResponse, err := kfpAPI.FindCachedTask(ctx, &apiv2.FindCachedTaskRequest{
		Namespace:        opts.Namespace,
		CacheFingerprint: fingerPrint,
	})
	if err != nil {
		return "", nil, fmt.Errorf("failure while finding cached task: %w", err)
	}
	if cachedTaskResponse.GetTask() == nil {
		glog.Infof("No cached tasks found for task {%s}", opts.Task.GetTaskInfo().GetName())
		return fingerPrint, nil, nil
	}

	glog.V(4).Infof("Got a cache hit for task {%s}", opts.Task.GetTaskInfo().GetName())
	return fingerPrint, cachedTaskResponse.GetTask(), nil
}
