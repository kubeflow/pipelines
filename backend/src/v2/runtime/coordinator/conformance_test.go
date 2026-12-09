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

package coordinator

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"
	"sigs.k8s.io/yaml"
)

var updateConformance = flag.Bool("update-conformance", false, "rewrite testdata/conformance.txt from the current behavior")

const (
	compiledPipelines = "../../../../../test_data/sdk_compiled_pipelines/valid"
	conformanceReport = "testdata/conformance.txt"
)

// classify reports whether the runtime accepts a compiled pipeline file, and
// if not, why.
func classify(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	documents := strings.Split(string(content), "\n---\n")

	encoded, err := yaml.YAMLToJSON([]byte(documents[0]))
	require.NoError(t, err, path)
	spec := &structpb.Struct{}
	require.NoError(t, protojson.Unmarshal(encoded, spec), path)

	var platform *pipelinespec.PlatformSpec
	if len(documents) > 1 {
		encoded, err := yaml.YAMLToJSON([]byte(documents[1]))
		require.NoError(t, err, path)
		platform = &pipelinespec.PlatformSpec{}
		require.NoError(t, (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(encoded, platform), path)
	}

	err = Validate(&pipelinespec.PipelineJob{PipelineSpec: spec}, platform, fullCapabilities)
	if err == nil {
		return "accepted"
	}
	reason := err.Error()
	reason = strings.TrimPrefix(reason, "the KFP runtime does not support this pipeline yet: ")
	reason = strings.TrimSuffix(reason, ". Run it on an Argo Workflows deployment")
	return "rejected: " + reason
}

// TestConformance_CompiledPipelines pins which of the repository's compiled
// test pipelines the runtime accepts, and why it rejects the others. The
// report is the reviewable record of the runtime's coverage: a change in what
// is supported shows up as a diff to it.
//
// Regenerate it with:
//
//	go test ./backend/src/v2/runtime/coordinator -run TestConformance -update-conformance
func TestConformance_CompiledPipelines(t *testing.T) {
	var files []string
	require.NoError(t, filepath.WalkDir(compiledPipelines, func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && strings.HasSuffix(path, ".yaml") {
			files = append(files, path)
		}
		return err
	}))
	require.NotEmpty(t, files)
	sort.Strings(files)

	accepted := 0
	var report strings.Builder
	for _, file := range files {
		name, err := filepath.Rel(compiledPipelines, file)
		require.NoError(t, err)
		classification := classify(t, file)
		if classification == "accepted" {
			accepted++
		}
		fmt.Fprintf(&report, "%s: %s\n", filepath.ToSlash(name), classification)
	}
	summary := fmt.Sprintf("# %d of %d compiled test pipelines accepted by the KFP runtime.\n# Regenerate: go test ./backend/src/v2/runtime/coordinator -run TestConformance -update-conformance\n", accepted, len(files))
	current := summary + report.String()

	if *updateConformance {
		require.NoError(t, os.MkdirAll(filepath.Dir(conformanceReport), 0o755))
		require.NoError(t, os.WriteFile(conformanceReport, []byte(current), 0o644))
		return
	}
	pinned, err := os.ReadFile(conformanceReport)
	require.NoError(t, err, "regenerate the report with -update-conformance")
	require.Equal(t, string(pinned), current, "the runtime's pipeline coverage changed; review the difference and regenerate the report with -update-conformance")
}
