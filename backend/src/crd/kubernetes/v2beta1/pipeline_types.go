/*
Copyright 2025.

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
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// PipelineSpec defines the desired state of Pipeline.
type PipelineSpec struct {
	DisplayName string            `json:"displayName,omitempty"`
	Description string            `json:"description,omitempty"`
	Tags        map[string]string `json:"tags,omitempty"`

	// DefaultVersionName pins the version used when a run does not name one. Matches a
	// PipelineVersion's spec.versionName, or its object name when that is unset.
	// Defaults to the most recently created version.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9\.\-]*[a-z0-9])?$`
	DefaultVersionName string `json:"defaultVersionName,omitempty"`
}

// +kubebuilder:object:root=true

// Pipeline is the Schema for the pipelines API.
type Pipeline struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec PipelineSpec `json:"spec,omitempty"`
}

// +kubebuilder:object:root=true

// PipelineList contains a list of Pipeline.
type PipelineList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Pipeline `json:"items"`
}

func FromPipelineModel(pipeline model.Pipeline) Pipeline {
	return Pipeline{
		ObjectMeta: metav1.ObjectMeta{
			Name:      pipeline.Name,
			Namespace: pipeline.Namespace,
			UID:       types.UID(pipeline.UUID),
		},
		Spec: PipelineSpec{
			DisplayName: pipeline.DisplayName,
			Description: string(pipeline.Description),
			Tags:        pipeline.Tags,
		},
	}
}

func (p *Pipeline) ToModel() *model.Pipeline {
	pipelineStatus := model.PipelineCreating

	return &model.Pipeline{
		Name:           p.Name,
		DisplayName:    p.effectiveDisplayName(),
		Description:    model.LargeText(p.Spec.Description),
		Namespace:      p.Namespace,
		UUID:           string(p.UID),
		CreatedAtInSec: p.CreationTimestamp.Unix(),
		Status:         pipelineStatus,
		Tags:           p.Spec.Tags,
	}
}

func (p *Pipeline) effectiveDisplayName() string {
	if p.Spec.DisplayName != "" {
		return p.Spec.DisplayName
	}
	return p.Name
}

func (p *Pipeline) GetField(name string) interface{} {
	switch name {
	case "pipelines.UUID":
		return p.UID
	case "pipelines.pipeline_id":
		return p.UID
	case "pipelines.Name":
		return p.Name
	case "pipelines.DisplayName":
		return p.effectiveDisplayName()
	case "pipelines.CreatedAtInSec":
		return p.CreationTimestamp.Unix()
	case "pipelines.Description":
		return p.Spec.Description
	case "pipelines.namespace":
		return p.Namespace
	case "pipelines.Namespace":
		return p.Namespace
	default:
		return nil
	}
}

func init() {
	SchemeBuilder.Register(&Pipeline{}, &PipelineList{})
}
