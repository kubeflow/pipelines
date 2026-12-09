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

package runtime

import "strings"

// pythonExecutorModules are the modules through which the KFP SDK runs a
// Python component's function, by SDK generation.
var pythonExecutorModules = []string{"kfp.dsl.executor_main", "kfp.components.executor_main"}

// IsLightweightPythonComponent reports whether a component's command is the
// one the KFP SDK generates for a lightweight Python component: a shell
// program that installs the component's packages and then runs its function
// from source carried in the command itself.
//
// Such a component needs a Python interpreter but nothing else of its image,
// so it can run without a container. A containerized Python component starts
// the same module directly and takes its code from its image; any other
// command is a container component.
func IsLightweightPythonComponent(command []string) bool {
	for _, module := range pythonExecutorModules {
		if len(command) >= 3 && command[0] == "python3" && command[1] == "-m" && command[2] == module {
			return false
		}
	}
	for _, part := range command {
		for _, module := range pythonExecutorModules {
			if strings.Contains(part, module) {
				return true
			}
		}
	}
	return false
}
