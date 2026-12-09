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

// The marks of the launcher the KFP SDK generates for a lightweight Python
// component: it writes the element of the command that follows it, the
// component's source, to a file of its own making, and runs that file.
const (
	writesItsSource  = `printf "%s" "$0" > "$program_path/ephemeral_component.py"`
	runsThatSource   = `--component_module_path`
	sourceFileMarker = `"$program_path/ephemeral_component.py"`
)

// IsLightweightPythonComponent reports whether a component's command is the
// one the KFP SDK generates for a lightweight Python component: a shell
// program that installs the component's packages and then runs its function
// from source carried in the command itself.
//
// Such a component needs a Python interpreter but nothing else of its image,
// so it can run without a container. Any other command is taken for one that
// needs its image, including one that only starts the same executor module:
// a containerized Python component does, with its code in its image, whether
// it starts the module directly, by an interpreter's full path, or from a
// shell. What is required is therefore the launcher's own shape, in one
// element of the command: it writes the next element to a file and runs the
// executor module on that file. The source must follow it.
func IsLightweightPythonComponent(command []string) bool {
	for index, part := range command {
		if index+1 >= len(command) {
			// Nothing follows that could be the source.
			break
		}
		if !strings.Contains(part, writesItsSource) {
			continue
		}
		for _, module := range pythonExecutorModules {
			_, afterModule, runsModule := strings.Cut(part, "-m "+module)
			if !runsModule {
				continue
			}
			_, afterFlag, hasFlag := strings.Cut(afterModule, runsThatSource)
			if hasFlag && strings.HasPrefix(strings.TrimLeft(afterFlag, " \t\\\n"), sourceFileMarker) {
				return true
			}
		}
	}
	return false
}
