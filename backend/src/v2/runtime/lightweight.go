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

// pythonExecutorModules are the SDK's executor modules, by SDK generation.
var pythonExecutorModules = []string{"kfp.dsl.executor_main", "kfp.components.executor_main"}

// Marks of the SDK's launcher for lightweight components, which writes the
// source that follows it to a file and runs it.
const (
	writesItsSource  = `printf "%s" "$0" > "$program_path/ephemeral_component.py"`
	runsThatSource   = `--component_module_path`
	sourceFileMarker = `"$program_path/ephemeral_component.py"`
)

// IsLightweightPythonComponent reports whether a command is the SDK's for a
// lightweight Python component, which carries its source in the command and so
// needs only Python, not its image.
//
// Containerized components start the same executor module but keep their code
// in the image. So the launcher's exact shape is required: one element that
// writes the next to a file and runs the module on it.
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
