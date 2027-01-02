// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package resource

import (
	"context"
	"errors"
	"time"

	"github.com/golang/glog"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	apiserverPlugins "github.com/kubeflow/pipelines/backend/src/apiserver/plugins"
	"github.com/kubeflow/pipelines/backend/src/common/util"
)

// pluginParentTimeout bounds a plugin lookup that a later report can repeat, so
// that an unreachable plugin backend cannot hold the report for the whole
// plugin operation budget. It is a variable so that tests can shorten it.
var pluginParentTimeout = 10 * time.Second

// pluginParentFinalTimeout bounds a lookup that no later report can repeat: the
// adoption of a run from a terminal report, the terminal restore and the
// removal of an orphan. It is a variable so that tests can shorten it.
var pluginParentFinalTimeout = 30 * time.Second

// closeOrphanPluginParents ends the plugin parents of a Workflow that was
// removed because its run was never stored. No later report arrives for the
// Workflow, so the calls outlive a canceled request and failures are only
// logged.
func (r *ResourceManager) closeOrphanPluginParents(ctx context.Context, runID string, execution util.ExecutionSpec) {
	recoverer, ok := r.pluginDispatcher.(apiserverPlugins.PluginParentRecoverer)
	if !ok {
		return
	}
	namespace := execution.ExecutionNamespace()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pluginParentFinalTimeout)
	defer cancel()
	if err := recoverer.OnOrphanRemoved(ctx, runID, namespace, execution); err != nil {
		glog.Warningf("Failed to close plugin parents of removed orphan run %q in namespace %q: %v", runID, namespace, err)
	}
}

// restorePluginsOutput gives a run the plugin parents its creator recorded on
// the Workflow, so that the terminal report ends them. Failures are logged. It
// returns true when a later attempt can succeed, such as when the plugin
// backend is unavailable.
func (r *ResourceManager) restorePluginsOutput(ctx context.Context, run *model.Run, execution util.ExecutionSpec, budget time.Duration) (retry bool) {
	recoverer, ok := r.pluginDispatcher.(apiserverPlugins.PluginParentRecoverer)
	if !ok {
		return false
	}
	namespace := execution.ExecutionNamespace()
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	outputs, err := recoverer.RecoverPluginsOutput(ctx, run.UUID, namespace, execution)
	if err != nil {
		glog.Warningf("Failed to recover plugin parents of run %q in namespace %q: %v", run.UUID, namespace, err)
	}
	retry = errors.Is(err, apiserverPlugins.ErrTransientRecovery)
	if len(outputs) == 0 {
		return retry
	}
	serialized, err := apiserverPlugins.SerializePluginsOutput(outputs)
	if err != nil {
		glog.Warningf("Failed to record recovered plugin parents on run %q: %v", run.UUID, err)
		return retry
	}
	run.PluginsOutputString = serialized
	return retry
}
