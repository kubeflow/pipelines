// Copyright 2025 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package proto_tests

import (
	"testing"

	// Load both API versions into the protobuf registry.
	_ "github.com/kubeflow/pipelines/backend/api/v1beta1/go_client"
	_ "github.com/kubeflow/pipelines/backend/api/v2beta1/go_client"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

func TestLegacyVisualizationServiceRemoved(t *testing.T) {
	for _, pkg := range []protoreflect.FullName{"api", "kubeflow.pipelines.backend.api.v2beta1"} {
		if _, err := protoregistry.GlobalFiles.FindDescriptorByName(pkg.Append("RunService")); err != nil {
			t.Fatalf("missing run service in %s: %v", pkg, err)
		}
		if _, err := protoregistry.GlobalFiles.FindDescriptorByName(pkg.Append("VisualizationService")); err != protoregistry.NotFound {
			t.Errorf("expected %s.VisualizationService to be absent, got %v", pkg, err)
		}
	}
}
