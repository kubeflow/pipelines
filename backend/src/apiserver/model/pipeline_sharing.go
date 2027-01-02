// Copyright 2026 The Kubeflow Authors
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

package model

import (
	"sort"
	"strings"

	"github.com/kubeflow/pipelines/backend/src/common/util"
	k8svalidation "k8s.io/apimachinery/pkg/util/validation"
)

// MaxSharedNamespacesPerPipeline caps how many consumer namespaces a pipeline
// can be shared with. It bounds the per-request authorization fan-out.
const MaxSharedNamespacesPerPipeline = 20

// NormalizeSharedNamespaces validates the consumer namespaces of a pipeline
// owned by ownerNamespace and returns them sorted and de-duplicated. A nil
// input stays nil (no change requested); an empty input returns an empty,
// non-nil slice (unshare).
func NormalizeSharedNamespaces(ownerNamespace string, namespaces []string) ([]string, error) {
	if namespaces == nil {
		return nil, nil
	}
	if len(namespaces) > 0 && (ownerNamespace == "" || ownerNamespace == NoNamespace) {
		return nil, util.NewInvalidInputError("only a pipeline that belongs to a namespace can be shared with other namespaces; upload it to your namespace first")
	}
	unique := make(map[string]struct{}, len(namespaces))
	for _, namespace := range namespaces {
		if errs := k8svalidation.IsDNS1123Label(namespace); len(errs) > 0 {
			return nil, util.NewInvalidInputError("invalid consumer namespace %q: %s", namespace, strings.Join(errs, "; "))
		}
		if namespace == ownerNamespace {
			return nil, util.NewInvalidInputError("consumer namespace %q is the pipeline's own namespace", namespace)
		}
		unique[namespace] = struct{}{}
	}
	if len(unique) > MaxSharedNamespacesPerPipeline {
		return nil, util.NewInvalidInputError("a pipeline can be shared with at most %d namespaces, got %d", MaxSharedNamespacesPerPipeline, len(unique))
	}
	normalized := make([]string, 0, len(unique))
	for namespace := range unique {
		normalized = append(normalized, namespace)
	}
	sort.Strings(normalized)
	return normalized, nil
}
