// Copyright 2026 The Kubeflow Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
// http://www.apache.org/licenses/LICENSE-2.0
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package resource

import (
	"encoding/json"
	"errors"
	"os"
	"strings"

	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	kvalidation "k8s.io/apimachinery/pkg/util/validation"
)

const importedArtifactRootsEnv = "KFP_IMPORTED_ARTIFACT_ROOTS"

// ErrImportedArtifactKeyUnauthorized means untrusted history selected storage
// outside the destination namespace's operator-approved roots.
var ErrImportedArtifactKeyUnauthorized = errors.New("imported artifact location is not authorized for this run")

type importedArtifactRoot struct {
	Bucket string `json:"bucket"`
	Prefix string `json:"prefix"`
}

// Imported manifests nominate object keys, but cannot grant access to an
// object's location. The API server always reads from its configured bucket.
func authorizeImportedArtifactKey(run *model.Run, key string) error {
	return importedArtifactKeyPolicy(run, key,
		common.GetStringConfigWithDefault("ObjectStoreConfig.BucketName", ""),
		os.Getenv(importedArtifactRootsEnv))
}

func importedArtifactKeyPolicy(run *model.Run, key, bucket, rawGrants string) error {
	deny := func() error {
		return util.NewFailedPreconditionError(ErrImportedArtifactKeyUnauthorized, "Imported artifact location is not authorized for this run")
	}
	if run == nil || len(kvalidation.IsDNS1123Label(run.Namespace)) != 0 || !safeImportedArtifactPath(key) {
		return deny()
	}
	canonical := "private-artifacts/" + run.Namespace + "/"
	if strings.HasPrefix(key, canonical) {
		return nil
	}
	if rawGrants == "" || bucket == "" {
		return deny()
	}
	var grants map[string][]importedArtifactRoot
	if err := json.Unmarshal([]byte(rawGrants), &grants); err != nil {
		return deny()
	}
	// Validate the entire operator policy. An ambiguous root for any tenant
	// invalidates it, rather than making authorization depend on map order.
	all := make([]struct {
		namespace string
		root      importedArtifactRoot
	}, 0)
	for namespace, roots := range grants {
		if len(kvalidation.IsDNS1123Label(namespace)) != 0 {
			return deny()
		}
		for _, root := range roots {
			if root.Bucket == "" || !strings.HasSuffix(root.Prefix, "/") || !safeImportedArtifactPath(strings.TrimSuffix(root.Prefix, "/")) {
				return deny()
			}
			// The built-in root belongs to exactly one namespace. Custom roots
			// elsewhere may be flat, provided the operator grants them uniquely.
			if strings.HasPrefix(root.Prefix, "private-artifacts/") && !strings.HasPrefix(root.Prefix, "private-artifacts/"+namespace+"/") {
				return deny()
			}
			for _, previous := range all {
				if namespace != previous.namespace && root.Bucket == previous.root.Bucket && (strings.HasPrefix(root.Prefix, previous.root.Prefix) || strings.HasPrefix(previous.root.Prefix, root.Prefix)) {
					return deny()
				}
			}
			all = append(all, struct {
				namespace string
				root      importedArtifactRoot
			}{namespace, root})
		}
	}
	for _, grant := range all {
		if grant.namespace == run.Namespace && grant.root.Bucket == bucket && strings.HasPrefix(key, grant.root.Prefix) {
			return nil
		}
	}
	return deny()
}

func safeImportedArtifactPath(path string) bool {
	if path == "" || strings.HasPrefix(path, "/") || strings.ContainsAny(path, "\\%?#") {
		return false
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
		for _, character := range segment {
			if character <= 0x20 || character == 0x7f {
				return false
			}
		}
	}
	return true
}
