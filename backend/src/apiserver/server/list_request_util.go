// Copyright 2018 The Kubeflow Authors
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

package server

import (
	"fmt"
	"net/url"
	"strings"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/filter"
	"github.com/kubeflow/pipelines/backend/src/apiserver/list"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"google.golang.org/protobuf/encoding/protojson"
)

const defaultPageSize = 20

// parseAPIFilter attempts to decode a JSON-stringified or url-encoded
// JSON-stringified api filter object. Raw JSON is parsed before calling
// url.QueryUnescape so callers that pass unencoded JSON (such as the Python
// SDK over HTTP/grpc-gateway) do not have literal '+', '%', or '%XX'
// sequences corrupted or rejected by a second unescape. An empty string is
// considered valid input, and equivalent to the nil filter, which trivially
// does nothing.
func parseAPIFilter(encoded string) (*apiv2.Filter, error) {
	if encoded == "" {
		return nil, nil
	}
	if f, err := unmarshalAPIFilterJSON(encoded); err == nil {
		return f, nil
	}
	decoded, err := url.QueryUnescape(encoded)
	if err != nil {
		return nil, util.NewInvalidInputError("failed to parse valid filter from %q: %v", encoded, err)
	}

	f, err := unmarshalAPIFilterJSON(decoded)
	if err != nil {
		return nil, util.NewInvalidInputError("failed to parse valid filter from %q: %v", encoded, err)
	}
	return f, nil
}

func unmarshalAPIFilterJSON(raw string) (*apiv2.Filter, error) {
	transformedJSON, err := transformJSONForBackwardCompatibility(raw)
	if err != nil {
		fmt.Printf("Failed to transform JSON: %v\n", err)
		return nil, err
	}

	f := &apiv2.Filter{}
	if err := protojson.Unmarshal([]byte(transformedJSON), f); err != nil {
		return nil, err
	}
	return f, nil
}

// Validates list options for a given resource and listing parameters.
// Filters are decoded using the v2 schema.
func validatedListOptions(listable list.Listable, pageToken string, pageSize int, sortBy string, filterSpec string) (*list.Options, error) {
	defaultOpts := func() (*list.Options, error) {
		if listable == nil {
			return nil, util.NewInvalidInputError("Please specify a valid type to list. E.g., list runs or list jobs")
		}
		f, err := parseAPIFilter(filterSpec)
		if err != nil {
			return nil, err
		}
		newFilter, err := filter.New(f)
		if err != nil {
			return nil, err
		}

		return list.NewOptions(listable, pageSize, sortBy, newFilter)
	}

	if pageToken == "" {
		return defaultOpts()
	}

	opts, err := list.NewOptionsFromToken(pageToken, pageSize)
	if err != nil {
		return nil, err
	}

	if listable == nil {
		return nil, util.NewInvalidInputError("Please specify a valid type to list. E.g., list runs or list jobs")
	}
	if opts.Filter != nil {
		// Comparison metadata is derived from the current model, not part of
		// the user's criteria. Restore it even when only a token is supplied.
		opts.Filter.SetCaseInsensitiveFields(listable.APIToModelFieldMap(), listable.GetModelName(), listable.CaseInsensitiveFields())
	}

	if sortBy != "" || filterSpec != "" {
		// Sanity check that these match the page token.
		do, err := defaultOpts()
		if err != nil {
			return nil, err
		}

		if !opts.Matches(do) {
			return nil, util.NewInvalidInputError("page token does not match the supplied sort by and/or filtering criteria. Either specify the same criteria or leave the latter empty if page token is specified")
		}
	}

	if err := opts.ValidateOrdering(listable); err != nil {
		return nil, err
	}
	return opts, nil
}

// transformJSONForBackwardCompatibility replaces specific JSON key names to maintain
// backward compatibility with older APIs. Previously, KFP deviated from the typical
// snake_case naming convention for protobuf field names for Filter predicate values.
// This function replaces specific JSON key names to maintain backward compatibility
// with older APIs.
// See Predicate.value in backend/api/v2/filter.proto for these values.
// Previously
func transformJSONForBackwardCompatibility(jsonStr string) (string, error) {
	replacer := strings.NewReplacer(
		`"intValue":`, `"int_value":`,
		`"longValue":`, `"long_value":`,
		`"stringValue":`, `"string_value":`,
		`"timestampValue":`, `"timestamp_value":`,
		`"intValues":`, `"int_values":`,
		`"longValues":`, `"long_values":`,
		`"stringValues":`, `"string_values":`,
	)
	return replacer.Replace(jsonStr), nil
}

// validateFilterV2Artifact creates filter context for artifacts based on namespace
func validateFilterV2Artifact(namespace string) (*model.FilterContext, error) {
	filterContext := &model.FilterContext{}
	if namespace != "" {
		filterContext.ReferenceKey = &model.ReferenceKey{
			Type: model.NamespaceResourceType,
			ID:   namespace,
		}
	}
	return filterContext, nil
}

// validateNonEmptyIDFilters rejects empty-string elements in ID filter lists.
// Returns the input unchanged when every element is non-empty.
func validateNonEmptyIDFilters(ids []string, fieldName string) error {
	for _, id := range ids {
		if id == "" {
			return util.NewInvalidInputError("%s must not contain empty values", fieldName)
		}
	}
	return nil
}

// validateFilterV2ArtifactTask creates filter contexts for artifact-task relationships.
// Empty-string IDs are rejected. At least one real ID filter is required; an empty
// FilterContext is never emitted because that would produce an unscoped store query.
func validateFilterV2ArtifactTask(taskIds, runIds, artifactIds []string) ([]*model.FilterContext, error) {
	if err := validateNonEmptyIDFilters(taskIds, "task_ids"); err != nil {
		return nil, err
	}
	if err := validateNonEmptyIDFilters(runIds, "run_ids"); err != nil {
		return nil, err
	}
	if err := validateNonEmptyIDFilters(artifactIds, "artifact_ids"); err != nil {
		return nil, err
	}

	var filterContexts []*model.FilterContext

	for _, taskID := range taskIds {
		filterContexts = append(filterContexts, &model.FilterContext{
			ReferenceKey: &model.ReferenceKey{
				Type: model.TaskResourceType,
				ID:   taskID,
			},
		})
	}

	for _, runID := range runIds {
		filterContexts = append(filterContexts, &model.FilterContext{
			ReferenceKey: &model.ReferenceKey{
				Type: model.RunResourceType,
				ID:   runID,
			},
		})
	}

	for _, artifactID := range artifactIds {
		filterContexts = append(filterContexts, &model.FilterContext{
			ReferenceKey: &model.ReferenceKey{
				Type: model.ArtifactResourceType,
				ID:   artifactID,
			},
		})
	}

	if len(filterContexts) == 0 {
		return nil, util.NewInvalidInputError("At least one filter (task_ids, run_ids, or artifact_ids) is required")
	}

	return filterContexts, nil
}
