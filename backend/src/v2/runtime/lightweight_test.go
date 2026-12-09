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

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsLightweightPythonComponent(t *testing.T) {
	bootstrap := `python3 -m pip install --quiet 'kfp==2.14.3' && "$0" "$@"`
	launch := `program_path=$(mktemp -d)

printf "%s" "$0" > "$program_path/ephemeral_component.py"
_KFP_RUNTIME=true python3 -m kfp.dsl.executor_main                         --component_module_path                         "$program_path/ephemeral_component.py"                         "$@"
`
	older := `program_path=$(mktemp -d)
printf "%s" "$0" > "$program_path/ephemeral_component.py"
python3 -m kfp.components.executor_main --component_module_path "$program_path/ephemeral_component.py" "$@"`
	source := "def add(a, b): ..."
	for name, test := range map[string]struct {
		command []string
		want    bool
	}{
		"lightweight Python component":         {[]string{"sh", "-c", bootstrap, "sh", "-ec", launch, source}, true},
		"lightweight component, no packages":   {[]string{"sh", "-ec", launch, source}, true},
		"lightweight component of older SDK":   {[]string{"sh", "-c", bootstrap, "sh", "-ec", older, source}, true},
		"containerized Python component":       {[]string{"python3", "-m", "kfp.dsl.executor_main"}, false},
		"containerized, interpreter by path":   {[]string{"/usr/local/bin/python3", "-m", "kfp.dsl.executor_main", "--component_module_path", "/app/component.py"}, false},
		"containerized, from a shell":          {[]string{"sh", "-c", "python3 -m kfp.dsl.executor_main --component_module_path /app/in_image.py"}, false},
		"containerized, from a shell, with $0": {[]string{"sh", "-c", `python3 -m kfp.dsl.executor_main --component_module_path /app/in_image.py "$0"`, "x"}, false},
		"the launcher without its source":      {[]string{"sh", "-ec", launch}, false},
		"runs another file than it wrote":      {[]string{"sh", "-ec", `printf "%s" "$0" > "$program_path/ephemeral_component.py"; python3 -m kfp.dsl.executor_main --component_module_path /app/in_image.py`, source}, false},
		"container component":                  {[]string{"sh", "-c", "echo hello"}, false},
		"no command":                           {nil, false},
	} {
		assert.Equal(t, test.want, IsLightweightPythonComponent(test.command), name)
	}
}
