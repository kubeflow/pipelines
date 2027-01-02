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
	"fmt"
	"slices"
	"strings"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/kubeflow/pipelines/backend/src/v2/component"
	k8score "k8s.io/api/core/v1"
)

// addImageVolumesToPodSpec mounts every oci:// input artifact as a Kubernetes image volume.
//
// It is the image-volume counterpart of addModelcarsToPodSpec. The image is mounted read-only
// at the parent directory of the artifact's local path, so the existing "<mount>/models" path
// that consumers read keeps working without a subPath. No init container, sidecar, shared
// process namespace or completion marker is needed.
//
// It does not check that the cluster supports image volumes. The caller must only use this
// function on clusters validated for it, and must not silently fall back to modelcars.
func addImageVolumesToPodSpec(
	artifacts map[string]*pipelinespec.ArtifactList,
	podSpec *k8score.PodSpec,
) error {
	// Visit artifacts in a stable order so that volume names are stable.
	names := make([]string, 0, len(artifacts))
	for name := range artifacts {
		names = append(names, name)
	}
	slices.Sort(names)

	// One volume serves every input that references the same URI, and distinct URIs that map
	// to the same mount path are rejected because Kubernetes requires mount paths to be unique.
	seenURIs := map[string]bool{}
	mountPaths := map[string]string{}
	for _, name := range names {
		for _, artifact := range artifacts[name].GetArtifacts() {
			uri := artifact.GetUri()
			if !strings.HasPrefix(uri, "oci://") || seenURIs[uri] {
				continue
			}
			seenURIs[uri] = true

			localPath, err := component.LocalPathForURI(uri)
			if err != nil {
				return fmt.Errorf("failed to compute the image volume mount path for %q: %w", uri, err)
			}
			mountPath := strings.TrimSuffix(localPath, "/models")
			if other, ok := mountPaths[mountPath]; ok {
				return fmt.Errorf("image URIs %q and %q map to the same mount path %q", other, uri, mountPath)
			}
			mountPaths[mountPath] = uri
			volumeName := fmt.Sprintf("oci-image-%d", len(seenURIs)-1)

			podSpec.Volumes = append(podSpec.Volumes, k8score.Volume{
				Name: volumeName,
				VolumeSource: k8score.VolumeSource{
					Image: &k8score.ImageVolumeSource{
						Reference: strings.TrimPrefix(uri, "oci://"),
						// Same policy the modelcar sidecar uses today.
						PullPolicy: k8score.PullIfNotPresent,
					},
				},
			})
			podSpec.Containers[0].VolumeMounts = append(podSpec.Containers[0].VolumeMounts, k8score.VolumeMount{
				Name:      volumeName,
				MountPath: mountPath,
				ReadOnly:  true,
			})
		}
	}
	return nil
}
