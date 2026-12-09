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

package docker

import (
	"context"

	"github.com/kubeflow/pipelines/backend/src/v2/runtime"
)

// stage prepares the attempt's host files and returns the container to run.
// Its errors carry a terminal failure condition: nothing has been launched.
//
// Each staged directory is bind-mounted at the path it has in the request,
// so the component reads and writes its inputs and outputs where its
// executor input says they are.
func (e *Executor) stage(ctx context.Context, request runtime.TaskExecutionRequest) (ContainerSpec, error) {
	prepared, err := e.staging.Prepare(ctx, request)
	if err != nil {
		return ContainerSpec{}, err
	}
	limits, err := limitsOf(prepared.ExecutorInput, request.Container.GetResources())
	if err != nil {
		return ContainerSpec{}, failed(runtime.FatalInfrastructureFailure, err)
	}
	mounts := make([]Mount, 0, len(prepared.Directories))
	for _, directory := range prepared.Directories {
		mounts = append(mounts, Mount{HostPath: directory.HostPath, ContainerPath: directory.RequestPath})
	}
	env := map[string]string{}
	for _, variable := range request.Container.GetEnv() {
		env[variable.GetName()] = variable.GetValue()
	}
	return ContainerSpec{
		Identity: request.Identity,
		Image:    request.Container.GetImage(),
		Command:  prepared.Command,
		Env:      env,
		Mounts:   mounts,
		Limits:   limits,
	}, nil
}
