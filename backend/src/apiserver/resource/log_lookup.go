// Copyright 2026 The Kubeflow Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
// http://www.apache.org/licenses/LICENSE-2.0
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package resource

import (
	"context"
	"errors"

	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
)

const maxLogLookups = 8

// SetLogPoolBudget must be called at startup before the server accepts requests.
// Limit logs to half a bounded pool, retaining one slot on single-connection DBs.
func (r *ResourceManager) SetLogPoolBudget(maxOpen int) {
	if maxOpen > 0 {
		r.logLookups = make(chan struct{}, min(maxLogLookups, max(1, maxOpen/2)))
	}
}

// ErrLogCapacity signals a rejected request, never a missing source.
var ErrLogCapacity = errors.New("log request capacity reached")

// A lookup holds a permit only while accessing SQL. Never keep a permit
// during a Kubernetes request, object read or long-lived follow.
func (r *ResourceManager) acquireLogLookup() bool {
	if r.logLookups == nil {
		return true
	}
	select {
	case r.logLookups <- struct{}{}:
		return true
	default:
		return false
	}
}

func (r *ResourceManager) releaseLogLookup() {
	if r.logLookups != nil {
		<-r.logLookups
	}
}

func (r *ResourceManager) getLogRun(ctx context.Context, runID string) (*model.Run, error) {
	if !r.acquireLogLookup() {
		return nil, ErrLogCapacity
	}
	defer r.releaseLogLookup()
	return r.runStore.GetRunWithoutTasks(ctx, runID)
}

func (r *ResourceManager) logNamespace(ctx context.Context, run *model.Run) (string, error) {
	if !r.IsEmptyNamespace(run.Namespace) {
		return run.Namespace, nil
	}
	if !r.acquireLogLookup() {
		return "", ErrLogCapacity
	}
	defer r.releaseLogLookup()
	return r.namespaceFromExperiment(ctx, run.ExperimentId)
}

// GetRunLogScope resolves the namespace and workflow for log authorization.
func (r *ResourceManager) GetRunLogScope(ctx context.Context, runID string) (namespace, workflow string, err error) {
	if !r.acquireLogLookup() {
		return "", "", ErrLogCapacity
	}
	defer r.releaseLogLookup()
	return r.runStore.GetRunLogScope(ctx, runID)
}
