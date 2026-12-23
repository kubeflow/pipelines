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

package component

const (
	VolumePathKFPLauncher = "/kfp-launcher"
	KFPLauncherPath       = VolumePathKFPLauncher + "/launch"

	// Env var names
	EnvPodName    = "KFP_POD_NAME"
	EnvPodUID     = "KFP_POD_UID"
	EnvNamespace  = "NAMESPACE"
	EnvRetryIndex = "KFP_RETRY_INDEX"

	// Workspace-related constants
	WorkspaceVolumeName = "kfp-workspace"
	WorkspaceMountPath  = "/kfp-workspace"
	// WorkspacePathPlaceholder is replaced by WorkspaceMountPath in parameter
	// values.
	WorkspacePathPlaceholder = "{{$.workspace_path}}"
)
