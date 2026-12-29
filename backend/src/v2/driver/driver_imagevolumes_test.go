// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package driver

import (
	"testing"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	k8score "k8s.io/api/core/v1"
)

func imageVolumeArtifacts(uris ...string) map[string]*pipelinespec.ArtifactList {
	list := &pipelinespec.ArtifactList{}
	for _, uri := range uris {
		list.Artifacts = append(list.Artifacts, &pipelinespec.RuntimeArtifact{Uri: uri})
	}
	return map[string]*pipelinespec.ArtifactList{"models": list}
}

func newMainOnlyPodSpec() *k8score.PodSpec {
	return &k8score.PodSpec{Containers: []k8score.Container{{Name: "main"}}}
}

func Test_addImageVolumesToPodSpec_mountsImageReadOnlyWithoutModelcarContainers(t *testing.T) {
	podSpec := newMainOnlyPodSpec()

	err := addImageVolumesToPodSpec(imageVolumeArtifacts("oci://registry.domain.local/my-model:latest"), podSpec)

	require.NoError(t, err)
	assert.Equal(t, []k8score.Volume{{
		Name: "oci-image-0",
		VolumeSource: k8score.VolumeSource{Image: &k8score.ImageVolumeSource{
			Reference:  "registry.domain.local/my-model:latest",
			PullPolicy: k8score.PullIfNotPresent,
		}},
	}}, podSpec.Volumes)
	// The image is mounted at the parent of /models, so the existing ".../models" path still works.
	assert.Equal(t, []k8score.VolumeMount{{
		Name:      "oci-image-0",
		MountPath: "/oci/registry.domain.local_my-model:latest",
		ReadOnly:  true,
	}}, podSpec.Containers[0].VolumeMounts)
	assert.Len(t, podSpec.Containers, 1, "no sidecar")
	assert.Empty(t, podSpec.InitContainers, "no init container")
	assert.Nil(t, podSpec.ShareProcessNamespace, "no shared process namespace")
}

func Test_addImageVolumesToPodSpec_repeatedURIReusesVolume(t *testing.T) {
	const uri = "oci://registry.domain.local/my-model:latest"
	podSpec := newMainOnlyPodSpec()

	require.NoError(t, addImageVolumesToPodSpec(imageVolumeArtifacts(uri, uri), podSpec))

	assert.Len(t, podSpec.Volumes, 1)
	assert.Len(t, podSpec.Containers[0].VolumeMounts, 1)
}

func Test_addImageVolumesToPodSpec_multipleImagesGetStableNames(t *testing.T) {
	artifacts := map[string]*pipelinespec.ArtifactList{
		"b_model": {Artifacts: []*pipelinespec.RuntimeArtifact{{Uri: "oci://reg.io/team/second:v1"}}},
		"a_model": {Artifacts: []*pipelinespec.RuntimeArtifact{{Uri: "oci://reg.io/team/first:v1"}}},
	}
	podSpec := newMainOnlyPodSpec()

	require.NoError(t, addImageVolumesToPodSpec(artifacts, podSpec))

	require.Len(t, podSpec.Volumes, 2)
	assert.Equal(t, "oci-image-0", podSpec.Volumes[0].Name)
	assert.Equal(t, "reg.io/team/first:v1", podSpec.Volumes[0].Image.Reference)
	assert.Equal(t, "oci-image-1", podSpec.Volumes[1].Name)
	assert.Equal(t, "reg.io/team/second:v1", podSpec.Volumes[1].Image.Reference)
}

func Test_addImageVolumesToPodSpec_keepsDigestReference(t *testing.T) {
	podSpec := newMainOnlyPodSpec()

	require.NoError(t, addImageVolumesToPodSpec(imageVolumeArtifacts("oci://reg.io/team/model@sha256:abc123"), podSpec))

	require.Len(t, podSpec.Volumes, 1)
	assert.Equal(t, "reg.io/team/model@sha256:abc123", podSpec.Volumes[0].Image.Reference)
}

func Test_addImageVolumesToPodSpec_ignoresNonOCIArtifactsAndKeepsExistingVolumes(t *testing.T) {
	podSpec := newMainOnlyPodSpec()
	podSpec.Volumes = []k8score.Volume{{Name: "existing"}}

	require.NoError(t, addImageVolumesToPodSpec(imageVolumeArtifacts("gs://bucket/path", "minio://bucket/path"), podSpec))

	assert.Equal(t, []k8score.Volume{{Name: "existing"}}, podSpec.Volumes)
	assert.Empty(t, podSpec.Containers[0].VolumeMounts)
}

func Test_addImageVolumesToPodSpec_rejectsCollidingMountPaths(t *testing.T) {
	const firstURI = "oci://reg.io/a/b:v1"
	const secondURI = "oci://reg.io/a_b:v1"
	podSpec := newMainOnlyPodSpec()

	err := addImageVolumesToPodSpec(imageVolumeArtifacts(firstURI, secondURI), podSpec)

	require.Error(t, err)
	assert.Contains(t, err.Error(), firstURI)
	assert.Contains(t, err.Error(), secondURI)
	assert.Contains(t, err.Error(), "/oci/reg.io_a_b:v1")
}
