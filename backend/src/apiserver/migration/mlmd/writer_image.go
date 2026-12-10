// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package mlmd

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
)

const (
	cutoverImageAnnotation = "pipelines.kubeflow.org/mlmd-cutover-image"
	apiImageContainer      = "ml-pipeline-api-server"
	ociImageIndex          = "application/vnd.oci.image.index.v1+json"
	dockerManifestList     = "application/vnd.docker.distribution.manifest.list.v2+json"
	ociImageManifest       = "application/vnd.oci.image.manifest.v1+json"
	dockerImageManifest    = "application/vnd.docker.distribution.manifest.v2+json"
)

type cutoverImageEvidence struct {
	Index     string            `json:"index"`
	Manifests map[string]string `json:"manifests"`
}

type cutoverImageIDs struct {
	manifests map[string]bool
	configs   map[string]bool
}

// ValidateCutoverImage checks the candidate Deployment's pinned image and annotation.
func ValidateCutoverImage(deployment *appsv1.Deployment) error {
	_, err := verifiedCutoverImageIDs(
		apiContainerImage(deployment.Spec.Template.Spec.Containers),
		deployment.Annotations[cutoverImageAnnotation],
	)
	return err
}

func verifiedCutoverImageIDs(image, annotation string) (cutoverImageIDs, error) {
	if annotation == "" {
		return cutoverImageIDs{}, fmt.Errorf("mixed-platform MLMD cutover requires the %s annotation on the candidate Deployment", cutoverImageAnnotation)
	}
	repository, digest, pinned := strings.Cut(image, "@")
	if !pinned || repository == "" || !isSHA256Digest(digest) {
		return cutoverImageIDs{}, fmt.Errorf("candidate API image must be pinned to an image index SHA-256 digest")
	}
	var evidence cutoverImageEvidence
	if err := json.Unmarshal([]byte(annotation), &evidence); err != nil {
		return cutoverImageIDs{}, fmt.Errorf("invalid %s annotation: %w", cutoverImageAnnotation, err)
	}
	if !matchesImageDigest(evidence.Index, digest) {
		return cutoverImageIDs{}, fmt.Errorf("image index digest does not match the pinned API image")
	}

	var index struct {
		SchemaVersion int    `json:"schemaVersion"`
		MediaType     string `json:"mediaType"`
		Manifests     []struct {
			Digest       string            `json:"digest"`
			MediaType    string            `json:"mediaType"`
			ArtifactType string            `json:"artifactType"`
			Annotations  map[string]string `json:"annotations"`
			Platform     struct {
				OS           string `json:"os"`
				Architecture string `json:"architecture"`
			} `json:"platform"`
		} `json:"manifests"`
	}
	if err := json.Unmarshal([]byte(evidence.Index), &index); err != nil || index.SchemaVersion != 2 ||
		(index.MediaType != "" && index.MediaType != ociImageIndex && index.MediaType != dockerManifestList) {
		return cutoverImageIDs{}, fmt.Errorf("candidate image evidence must contain an OCI image index or Docker manifest list")
	}
	ids := cutoverImageIDs{manifests: make(map[string]bool), configs: make(map[string]bool)}
	for _, manifest := range index.Manifests {
		platform := manifest.Platform
		if !isImageManifest(manifest.MediaType) || manifest.ArtifactType != "" ||
			manifest.Annotations["vnd.docker.reference.type"] == "attestation-manifest" ||
			platform.OS == "" || platform.OS == "unknown" || platform.Architecture == "" || platform.Architecture == "unknown" {
			continue
		}
		if !isSHA256Digest(manifest.Digest) {
			return cutoverImageIDs{}, fmt.Errorf("candidate image index has an invalid platform manifest digest")
		}
		ids.manifests[manifest.Digest] = true
	}
	if len(ids.manifests) == 0 {
		return cutoverImageIDs{}, fmt.Errorf("candidate image index has no runnable platform manifests")
	}

	for digest, raw := range evidence.Manifests {
		if !ids.manifests[digest] || !matchesImageDigest(raw, digest) {
			return cutoverImageIDs{}, fmt.Errorf("child manifest digest does not match a runnable manifest from the pinned API image index")
		}
		var manifest struct {
			SchemaVersion int    `json:"schemaVersion"`
			MediaType     string `json:"mediaType"`
			ArtifactType  string `json:"artifactType"`
			Config        struct {
				Digest string `json:"digest"`
			} `json:"config"`
		}
		if err := json.Unmarshal([]byte(raw), &manifest); err != nil || manifest.SchemaVersion != 2 ||
			(manifest.MediaType != "" && !isImageManifest(manifest.MediaType)) ||
			manifest.ArtifactType != "" || !isSHA256Digest(manifest.Config.Digest) {
			return cutoverImageIDs{}, fmt.Errorf("verified child image manifest %s has no valid config digest", digest)
		}
		ids.configs[manifest.Config.Digest] = true
	}
	return ids, nil
}

func isImageManifest(mediaType string) bool {
	return mediaType == ociImageManifest || mediaType == dockerImageManifest
}

func isSHA256Digest(digest string) bool {
	return len(digest) == 71 && strings.HasPrefix(digest, "sha256:") &&
		strings.Trim(digest[7:], "0123456789abcdef") == ""
}

func matchesImageDigest(raw, digest string) bool {
	return digest == fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(raw)))
}

func (ids cutoverImageIDs) accepts(imageID string) bool {
	value := imageID
	if scheme, rest, found := strings.Cut(value, "://"); found {
		switch scheme {
		case "docker-pullable", "docker", "containerd", "cri-o":
			value = rest
		default:
			return false
		}
	}
	if repository, digest, found := strings.Cut(value, "@"); found {
		return repository != "" && ids.manifests[digest]
	}
	return ids.manifests[value] || ids.configs[value]
}

func apiContainerImage(containers []corev1.Container) string {
	for _, container := range containers {
		if container.Name == apiImageContainer {
			return container.Image
		}
	}
	return ""
}

func apiContainerImageID(statuses []corev1.ContainerStatus) string {
	for _, container := range statuses {
		if container.Name == apiImageContainer {
			return container.ImageID
		}
	}
	return ""
}

func checkStartupImages(deployment *appsv1.Deployment, pods []corev1.Pod, podName string) error {
	var ownImage, ownImageID string
	for _, pod := range pods {
		if pod.Name == podName && pod.DeletionTimestamp == nil {
			ownImage = apiContainerImage(pod.Spec.Containers)
			ownImageID = apiContainerImageID(pod.Status.ContainerStatuses)
			break
		}
	}
	if ownImage == "" || ownImageID == "" {
		return fmt.Errorf("current API pod image digest unavailable; cannot prove old writer fence")
	}
	image := apiContainerImage(deployment.Spec.Template.Spec.Containers)
	if image != ownImage {
		return fmt.Errorf("API Deployment template differs from current pod; old replicas may restart")
	}

	differentIDs := false
	for _, pod := range pods {
		if pod.DeletionTimestamp != nil {
			return fmt.Errorf("API pod %s is still terminating", pod.Name)
		}
		id := apiContainerImageID(pod.Status.ContainerStatuses)
		if id == "" {
			return fmt.Errorf("API pod %s has no verifiable image digest", pod.Name)
		}
		differentIDs = differentIDs || id != ownImageID
	}
	if !differentIDs {
		return nil
	}

	ids, err := verifiedCutoverImageIDs(image, deployment.Annotations[cutoverImageAnnotation])
	if err != nil {
		return fmt.Errorf("cannot verify differing API pod image IDs: %w", err)
	}
	for _, pod := range pods {
		if apiContainerImage(pod.Spec.Containers) != image {
			return fmt.Errorf("API pod %s specifies a different image than the pinned Deployment image", pod.Name)
		}
		if !ids.accepts(apiContainerImageID(pod.Status.ContainerStatuses)) {
			return fmt.Errorf("API pod %s runs an image outside the pinned API image index", pod.Name)
		}
	}
	return nil
}
