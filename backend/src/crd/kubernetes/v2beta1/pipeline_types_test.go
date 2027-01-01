/*
Copyright 2026 The Kubeflow Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v2beta1

import (
	"testing"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestPipelineGetField_DisplayNameMatchesToModel(t *testing.T) {
	tests := []struct {
		name     string
		pipeline *Pipeline
		want     string
	}{
		{
			name: "explicit display name",
			pipeline: &Pipeline{
				ObjectMeta: metav1.ObjectMeta{Name: "my-pipeline"},
				Spec:       PipelineSpec{DisplayName: "My Pipeline"},
			},
			want: "My Pipeline",
		},
		{
			name: "omitted display name falls back to resource name",
			pipeline: &Pipeline{
				ObjectMeta: metav1.ObjectMeta{Name: "my-pipeline"},
			},
			want: "my-pipeline",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.pipeline.GetField("pipelines.DisplayName"))
			assert.Equal(t, tc.want, tc.pipeline.ToModel().DisplayName)
		})
	}
}
