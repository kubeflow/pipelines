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
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/kubeflow/pipelines/backend/src/apiserver/storage"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/timestamppb"
	authorizationv1 "k8s.io/api/authorization/v1"
)

func TestMain(m *testing.M) {
	// Disable URL validation for tests (allows mock server URLs)
	viper.Set(common.PipelineURLValidationEnabled, "false")
	os.Exit(m.Run())
}

func createPipelineServer(resourceManager *resource.ResourceManager, httpClient *http.Client) *PipelineServer {
	return &PipelineServer{
		BasePipelineServer: &BasePipelineServer{
			resourceManager: resourceManager, httpClient: httpClient, options: &PipelineServerOptions{CollectMetrics: false},
		},
	}
}

func TestBuildPipelineName_QueryStringNotEmpty(t *testing.T) {
	pipelineName := buildPipelineName("pipeline one", "", "file one")
	assert.Equal(t, "pipeline one", pipelineName)
}

func TestBuildPipelineName(t *testing.T) {
	pipelineName := buildPipelineName("", "", "file one")
	assert.Equal(t, "file one", pipelineName)
}

func TestBuildPipelineName_empty(t *testing.T) {
	newName := buildPipelineName("", "", "")
	assert.Empty(t, newName)
}

func TestBuildPipelineName_display_name(t *testing.T) {
	newName := buildPipelineName("", "My display name", "filename")
	assert.Equal(t, "My display name", newName)
}

func TestPipelineServer_CreatePipeline(t *testing.T) {
	httpServer := httptest.NewServer(http.FileServer(http.Dir("test")))
	defer httpServer.Close()
	clientManager := resource.NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	pipelineServer := createPipelineServer(resourceManager, httpServer.Client())

	tests := []struct {
		name    string
		id      string
		arg     *apiv2.Pipeline
		want    *apiv2.Pipeline
		wantErr bool
		errMsg  string
	}{
		{
			"Valid - single user",
			DefaultFakeIDOne,
			&apiv2.Pipeline{
				Name:        "Pipeline #1",
				DisplayName: "Pipeline #1",
				Namespace:   "namespace1",
			},
			&apiv2.Pipeline{
				Name:        "Pipeline #1",
				DisplayName: "Pipeline #1",
				Namespace:   "",
			},
			false,
			"",
		},
		{
			"Valid - empty namespace",
			DefaultFakeIDTwo,
			&apiv2.Pipeline{
				Name:        "Pipeline 2",
				DisplayName: "Pipeline 2",
			},
			&apiv2.Pipeline{
				Name:        "Pipeline 2",
				DisplayName: "Pipeline 2",
				Namespace:   "",
			},
			false,
			"",
		},
		{
			"Invalid - duplicate name",
			DefaultFakeIDThree,
			&apiv2.Pipeline{
				DisplayName: "Pipeline 2",
			},
			nil,
			true,
			"The name Pipeline 2 already exist. Please specify a new name",
		},
		{
			"Invalid - missing name",
			DefaultFakeIDFour,
			&apiv2.Pipeline{
				Namespace: "namespace1",
			},
			nil,
			true,
			"name is required",
		},
		{
			name: "Invalid - name too long",
			id:   DefaultFakeIDOne,
			arg: &apiv2.Pipeline{
				Name:        strings.Repeat("a", 129),
				DisplayName: strings.Repeat("a", 129),
				Namespace:   "",
			},
			want:    nil,
			wantErr: true,
			errMsg:  "Pipeline.Name length cannot exceed 128",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientManager.UpdateUUID(util.NewFakeUUIDGeneratorOrFatal(tt.id, nil))
			resourceManager = resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
			pipelineServer = createPipelineServer(resourceManager, httpServer.Client())
			got, err := pipelineServer.CreatePipeline(context.Background(), &apiv2.CreatePipelineRequest{Pipeline: tt.arg})
			if tt.wantErr {
				assert.NotNil(t, err)
				assert.Contains(t, err.Error(), tt.errMsg)
			} else {
				assert.Nil(t, err)
				assert.NotEmpty(t, got.GetPipelineId())
				assert.NotEmpty(t, got.GetCreatedAt())
				tt.want.CreatedAt = got.GetCreatedAt()
				tt.want.PipelineId = got.GetPipelineId()
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestPipelineServer_CreatePipelineAndVersion_v2(t *testing.T) {
	httpServer := httptest.NewServer(http.FileServer(http.Dir("test")))
	defer httpServer.Close()
	tests := []struct {
		name    string
		request *apiv2.CreatePipelineAndVersionRequest
		want    *apiv2.Pipeline
		wantPv  *model.PipelineVersion
		wantErr bool
		errMsg  string
	}{
		{
			name: "Invalid - name too long",
			request: &apiv2.CreatePipelineAndVersionRequest{
				Pipeline: &apiv2.Pipeline{
					DisplayName: strings.Repeat("a", 129),
					Description: "pipeline description",
					Namespace:   "",
				},
				PipelineVersion: &apiv2.PipelineVersion{
					PackageUrl: &apiv2.Url{
						PipelineUrl: httpServer.URL + "/arguments-parameters.yaml",
					},
				},
			},
			want:    nil,
			wantPv:  nil,
			wantErr: true,
			errMsg:  "Pipeline.Name length cannot exceed 128",
		},
		{
			"Valid - yaml",
			&apiv2.CreatePipelineAndVersionRequest{
				Pipeline: &apiv2.Pipeline{
					DisplayName: "User's pipeline 1",
					Description: "Pipeline built by a user",
					Namespace:   "",
				},
				PipelineVersion: &apiv2.PipelineVersion{
					PackageUrl: &apiv2.Url{
						PipelineUrl: httpServer.URL + "/arguments-parameters.yaml",
					},
				},
			},
			&apiv2.Pipeline{
				PipelineId:  DefaultFakeUUID,
				CreatedAt:   &timestamppb.Timestamp{Seconds: 1},
				Name:        "User's pipeline 1",
				DisplayName: "User's pipeline 1",
				Description: "Pipeline built by a user",
				Namespace:   "",
			},
			&model.PipelineVersion{
				UUID:           DefaultFakeUUID,
				CreatedAtInSec: 2,
				PipelineId:     DefaultFakeUUID,
				Name:           "User's pipeline 1",
				DisplayName:    "User's pipeline 1",
				Description:    "Pipeline built by a user",
				Parameters:     "[]",
				Status:         model.PipelineVersionReady,
			},
			false,
			"",
		},
		{
			"Valid - large yaml",
			&apiv2.CreatePipelineAndVersionRequest{
				Pipeline: &apiv2.Pipeline{
					DisplayName: "User's pipeline 1",
					Description: "Pipeline built by a user",
					Namespace:   "",
				},
				PipelineVersion: &apiv2.PipelineVersion{
					PackageUrl: &apiv2.Url{
						PipelineUrl: httpServer.URL + "/xgboost_sample_pipeline.yaml",
					},
				},
			},
			&apiv2.Pipeline{
				PipelineId:  DefaultFakeUUID,
				CreatedAt:   &timestamppb.Timestamp{Seconds: 1},
				Name:        "User's pipeline 1",
				DisplayName: "User's pipeline 1",
				Description: "Pipeline built by a user",
				Namespace:   "",
			},
			&model.PipelineVersion{
				UUID:           DefaultFakeUUID,
				CreatedAtInSec: 2,
				PipelineId:     DefaultFakeUUID,
				Name:           "User's pipeline 1",
				DisplayName:    "User's pipeline 1",
				Parameters:     "[]",
				Description:    "Pipeline built by a user",
				Status:         model.PipelineVersionReady,
			},
			false,
			"",
		},
		{
			"Valid - tarball",
			&apiv2.CreatePipelineAndVersionRequest{
				Pipeline: &apiv2.Pipeline{
					DisplayName: "User's pipeline 1",
					Description: "Pipeline built by a user",
					Namespace:   "",
				},
				PipelineVersion: &apiv2.PipelineVersion{
					PackageUrl: &apiv2.Url{
						PipelineUrl: httpServer.URL + "/arguments_tarball/arguments.tar.gz",
					},
				},
			},
			&apiv2.Pipeline{
				PipelineId:  DefaultFakeUUID,
				CreatedAt:   &timestamppb.Timestamp{Seconds: 1},
				Name:        "User's pipeline 1",
				DisplayName: "User's pipeline 1",
				Description: "Pipeline built by a user",
				Namespace:   "",
			},
			&model.PipelineVersion{
				UUID:           DefaultFakeUUID,
				CreatedAtInSec: 2,
				PipelineId:     DefaultFakeUUID,
				Name:           "User's pipeline 1",
				DisplayName:    "User's pipeline 1",
				Parameters:     "[]",
				Description:    "Pipeline built by a user",
				Status:         model.PipelineVersionReady,
			},
			false,
			"",
		},
		{
			"Invalid - wrong yaml",
			&apiv2.CreatePipelineAndVersionRequest{
				Pipeline: &apiv2.Pipeline{
					DisplayName: "User's pipeline 1",
					Description: "Pipeline built by a user",
					Namespace:   "",
				},
				PipelineVersion: &apiv2.PipelineVersion{
					PackageUrl: &apiv2.Url{
						PipelineUrl: httpServer.URL + "/invalid-workflow.yaml",
					},
				},
			},
			nil,
			nil,
			true,
			"pipeline spec is invalid",
		},
	}
	for _, tt := range tests {
		clientManager := resource.NewFakeClientManagerOrFatal(
			util.NewFakeTimeForEpoch())
		resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
		pipelineServer := createPipelineServer(resourceManager, httpServer.Client())
		t.Run(tt.name, func(t *testing.T) {
			// Keep every fixture request on the local test server, including in merge queues.
			fixtureURL := tt.request.GetPipelineVersion().GetPackageUrl().GetPipelineUrl()
			require.True(t, strings.HasPrefix(fixtureURL, httpServer.URL+"/"), "non-local fixture: %s", fixtureURL)
			got, err := pipelineServer.CreatePipelineAndVersion(context.Background(), tt.request)
			if tt.wantErr {
				require.Error(t, err)
				assert.Nil(t, got)
				assert.Contains(t, err.Error(), tt.errMsg)
			} else {
				require.NoError(t, err)
				require.Equal(t, tt.want, got)
				pv, err := resourceManager.GetDefaultPipelineVersion(got.GetPipelineId())
				require.NoError(t, err)
				require.NotNil(t, pv)
				assert.NotEmpty(t, pv.PipelineSpec)
				assert.NotEmpty(t, pv.PipelineSpecURI)
				tt.wantPv.PipelineSpecURI = pv.PipelineSpecURI
				tt.wantPv.PipelineSpec = pv.PipelineSpec
				assert.Equal(t, tt.wantPv, pv)
			}
		})
	}
}

func TestRecoverClearTagsIntent(t *testing.T) {
	tests := []struct {
		name    string
		ctx     context.Context
		tags    map[string]string
		wantNil bool
		wantLen int
	}{
		{
			name:    "non-nil tags pass through unchanged",
			ctx:     context.Background(),
			tags:    map[string]string{"k": "v"},
			wantNil: false,
			wantLen: 1,
		},
		{
			name:    "nil tags without metadata stay nil",
			ctx:     context.Background(),
			tags:    nil,
			wantNil: true,
		},
		{
			name: "nil tags with clear header become empty map",
			ctx: metadata.NewIncomingContext(
				context.Background(),
				metadata.Pairs(common.ClearTagsMetadataKey, "true"),
			),
			tags:    nil,
			wantNil: false,
			wantLen: 0,
		},
		{
			name: "nil tags with wrong header value stay nil",
			ctx: metadata.NewIncomingContext(
				context.Background(),
				metadata.Pairs(common.ClearTagsMetadataKey, "false"),
			),
			tags:    nil,
			wantNil: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := recoverClearTagsIntent(tt.ctx, tt.tags)
			if tt.wantNil {
				assert.Nil(t, result)
			} else {
				assert.NotNil(t, result)
				assert.Len(t, result, tt.wantLen)
			}
		})
	}
}

func TestExtractTagFiltersFromFilterSpec(t *testing.T) {
	// Helper to build a URL-encoded filter JSON with given predicates.
	makeFilter := func(predicates ...string) string {
		return url.QueryEscape(fmt.Sprintf(`{"predicates":[%s]}`, strings.Join(predicates, ",")))
	}
	tagPredicate := func(key, value string) string {
		return fmt.Sprintf(`{"key":"%s","operation":"EQUALS","string_value":"%s"}`, key, value)
	}

	tests := []struct {
		name       string
		filterSpec string
		wantFilter string // expected remaining filter (empty means no remaining)
		wantTags   map[string]string
		wantErr    bool
		errMsg     string
	}{
		{
			name:       "empty filter spec",
			filterSpec: "",
			wantFilter: "",
			wantTags:   nil,
		},
		{
			name:       "no tag predicates",
			filterSpec: makeFilter(`{"key":"name","operation":"EQUALS","string_value":"my-pipeline"}`),
			wantTags:   nil,
		},
		{
			name:       "single tag predicate",
			filterSpec: makeFilter(tagPredicate("tags.env", "prod")),
			wantFilter: "",
			wantTags:   map[string]string{"env": "prod"},
		},
		{
			name:       "multiple tag predicates",
			filterSpec: makeFilter(tagPredicate("tags.env", "prod"), tagPredicate("tags.team", "ml")),
			wantFilter: "",
			wantTags:   map[string]string{"env": "prod", "team": "ml"},
		},
		{
			name:       "duplicate tag predicate with the same value",
			filterSpec: makeFilter(tagPredicate("tags.team", "ml"), tagPredicate("tags.team", "ml")),
			wantFilter: "",
			wantTags:   map[string]string{"team": "ml"},
		},
		{
			name:       "conflicting values for the same tag key",
			filterSpec: makeFilter(tagPredicate("tags.team", "alpha"), tagPredicate("tags.team", "beta")),
			wantErr:    true,
			errMsg:     "conflicting values for tag filter",
		},
		{
			name:       "mixed tag and non-tag predicates",
			filterSpec: makeFilter(`{"key":"name","operation":"EQUALS","string_value":"test"}`, tagPredicate("tags.env", "prod")),
			wantTags:   map[string]string{"env": "prod"},
		},
		{
			name:       "tag predicate with non-EQUALS operation",
			filterSpec: makeFilter(`{"key":"tags.env","operation":"NOT_EQUALS","string_value":"prod"}`),
			wantErr:    true,
			errMsg:     "only EQUALS operation is supported",
		},
		{
			name:       "raw JSON tag predicate preserves plus sign",
			filterSpec: `{"predicates":[{"key":"tags.team","operation":"EQUALS","string_value":"ml+gpu"}]}`,
			wantFilter: "",
			wantTags:   map[string]string{"team": "ml+gpu"},
		},
		{
			name:       "raw JSON tag predicate preserves literal percent",
			filterSpec: `{"predicates":[{"key":"tags.note","operation":"EQUALS","string_value":"100%_done"}]}`,
			wantFilter: "",
			wantTags:   map[string]string{"note": "100%_done"},
		},
		{
			name:       "raw JSON tag predicate preserves literal percent-hex",
			filterSpec: `{"predicates":[{"key":"tags.note","operation":"EQUALS","string_value":"a%20b"}]}`,
			wantFilter: "",
			wantTags:   map[string]string{"note": "a%20b"},
		},
		{
			name:       "raw JSON tag predicate supports legacy camelCase stringValue",
			filterSpec: `{"predicates":[{"key":"tags.team","operation":"EQUALS","stringValue":"ml+gpu"}]}`,
			wantFilter: "",
			wantTags:   map[string]string{"team": "ml+gpu"},
		},
		{
			name:       "pre-encoded JSON tag predicates decode special characters once",
			filterSpec: makeFilter(tagPredicate("tags.team", "ml+gpu"), tagPredicate("tags.pct", "100%_done"), tagPredicate("tags.note", "a%20b")),
			wantFilter: "",
			wantTags:   map[string]string{"team": "ml+gpu", "pct": "100%_done", "note": "a%20b"},
		},
		{
			name:       "raw JSON mixed tag and non-tag preserves special characters",
			filterSpec: `{"predicates":[{"key":"display_name","operation":"EQUALS","stringValue":"model+v2"},{"key":"description","operation":"EQUALS","stringValue":"100%_done"},{"key":"namespace","operation":"EQUALS","stringValue":"a%20b"},{"key":"tags.note","operation":"EQUALS","string_value":"a%20b"}]}`,
			wantFilter: "non-empty",
			wantTags:   map[string]string{"note": "a%20b"},
		},
		{
			name:       "pre-encoded JSON mixed tag and non-tag preserves special characters",
			filterSpec: makeFilter(`{"key":"display_name","operation":"EQUALS","stringValue":"model+v2"}`, `{"key":"description","operation":"EQUALS","stringValue":"100%_done"}`, `{"key":"namespace","operation":"EQUALS","stringValue":"a%20b"}`, tagPredicate("tags.team", "ml+gpu")),
			wantFilter: "non-empty",
			wantTags:   map[string]string{"team": "ml+gpu"},
		},
		{
			name:       "invalid percent escape returns invalid input error",
			filterSpec: "%zz",
			wantErr:    true,
			errMsg:     "failed to parse valid filter",
		},
		{
			name:       "malformed JSON returns invalid input error",
			filterSpec: `{"predicates":[`,
			wantErr:    true,
			errMsg:     "failed to parse valid filter",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			remainingFilter, tagFilters, err := extractTagFiltersFromFilterSpec(tt.filterSpec)
			if tt.wantErr {
				require.Error(t, err)
				var userErr *util.UserError
				require.ErrorAs(t, err, &userErr)
				assert.Equal(t, codes.InvalidArgument, userErr.ExternalStatusCode())
				assert.Contains(t, err.Error(), tt.errMsg)
				return
			}
			assert.Nil(t, err)
			if tt.wantTags == nil {
				assert.Nil(t, tagFilters)
			} else {
				assert.Equal(t, tt.wantTags, tagFilters)
			}
			if tt.wantFilter != "" {
				assert.NotEmpty(t, remainingFilter)
			}
			if strings.Contains(tt.name, "mixed tag and non-tag preserves special characters") {
				parsed, parseErr := parseAPIFilter(remainingFilter)
				require.NoError(t, parseErr)
				require.Len(t, parsed.GetPredicates(), 3)
				assert.Equal(t, "model+v2", parsed.GetPredicates()[0].GetStringValue())
				assert.Equal(t, "100%_done", parsed.GetPredicates()[1].GetStringValue())
				assert.Equal(t, "a%20b", parsed.GetPredicates()[2].GetStringValue())
			}
			// For the "no tag predicates" case, the original filter should be returned unchanged
			if tt.wantTags == nil && tt.filterSpec != "" {
				assert.Equal(t, tt.filterSpec, remainingFilter)
			}
		})
	}
}

func TestCanAccessPipeline_SharedPipeline_ReadAllowed(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")

	initEnvVars()
	clientManager := resource.NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	defer clientManager.Close()

	// Create a shared pipeline (empty namespace)
	pipeline, err := resourceManager.CreatePipeline(&model.Pipeline{
		Name:      "shared-pipeline",
		Namespace: "",
	})
	assert.Nil(t, err)

	pipelineServer := createPipelineServer(resourceManager, nil)

	md := metadata.New(map[string]string{common.GoogleIAPUserIdentityHeader: common.GoogleIAPUserIdentityPrefix + "user@google.com"})
	ctx := metadata.NewIncomingContext(context.Background(), md)

	// GET on shared pipeline should be allowed
	err = pipelineServer.canAccessPipeline(ctx, pipeline.UUID, &authorizationv1.ResourceAttributes{Verb: common.RbacResourceVerbGet})
	assert.Nil(t, err)

	// LIST on shared pipeline should be allowed
	err = pipelineServer.canAccessPipeline(ctx, "", &authorizationv1.ResourceAttributes{Verb: common.RbacResourceVerbList})
	assert.Nil(t, err)
}

func TestCanAccessPipeline_SharedPipeline_WriteUnauthorized(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")

	initEnvVars()
	clientManager := resource.NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	clientManager.SubjectAccessReviewClientFake = client.NewFakeSubjectAccessReviewClientUnauthorized()
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	defer clientManager.Close()

	// Create a shared pipeline (empty namespace)
	pipeline, err := resourceManager.CreatePipeline(&model.Pipeline{
		Name:      "shared-pipeline",
		Namespace: "",
	})
	assert.Nil(t, err)

	pipelineServer := createPipelineServer(resourceManager, nil)

	md := metadata.New(map[string]string{common.GoogleIAPUserIdentityHeader: common.GoogleIAPUserIdentityPrefix + "user@google.com"})
	ctx := metadata.NewIncomingContext(context.Background(), md)

	// DELETE on shared pipeline should be rejected for unauthorized user
	err = pipelineServer.canAccessPipeline(ctx, pipeline.UUID, &authorizationv1.ResourceAttributes{Verb: common.RbacResourceVerbDelete})
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "Failed to access shared pipeline")

	// UPDATE on shared pipeline should be rejected for unauthorized user
	err = pipelineServer.canAccessPipeline(ctx, pipeline.UUID, &authorizationv1.ResourceAttributes{Verb: common.RbacResourceVerbUpdate})
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "Failed to access shared pipeline")

	// CREATE on shared pipeline should be rejected for unauthorized user
	err = pipelineServer.canAccessPipeline(ctx, "", &authorizationv1.ResourceAttributes{Verb: common.RbacResourceVerbCreate})
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "Failed to access shared pipeline")
}

func TestCanAccessPipeline_SharedPipeline_WriteAuthorized(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")

	initEnvVars()
	clientManager := resource.NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	defer clientManager.Close()

	// Create a shared pipeline (empty namespace)
	pipeline, err := resourceManager.CreatePipeline(&model.Pipeline{
		Name:      "shared-pipeline",
		Namespace: "",
	})
	assert.Nil(t, err)

	pipelineServer := createPipelineServer(resourceManager, nil)

	md := metadata.New(map[string]string{common.GoogleIAPUserIdentityHeader: common.GoogleIAPUserIdentityPrefix + "user@google.com"})
	ctx := metadata.NewIncomingContext(context.Background(), md)

	// DELETE on shared pipeline should succeed for authorized user
	err = pipelineServer.canAccessPipeline(ctx, pipeline.UUID, &authorizationv1.ResourceAttributes{Verb: common.RbacResourceVerbDelete})
	assert.Nil(t, err)

	// UPDATE on shared pipeline should succeed for authorized user
	err = pipelineServer.canAccessPipeline(ctx, pipeline.UUID, &authorizationv1.ResourceAttributes{Verb: common.RbacResourceVerbUpdate})
	assert.Nil(t, err)
}

func TestCanAccessPipeline_SharedPipeline_ReadAllowed_EvenWhenUnauthorized(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")

	initEnvVars()
	clientManager := resource.NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	clientManager.SubjectAccessReviewClientFake = client.NewFakeSubjectAccessReviewClientUnauthorized()
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	defer clientManager.Close()

	// Create a shared pipeline (empty namespace)
	pipeline, err := resourceManager.CreatePipeline(&model.Pipeline{
		Name:      "shared-pipeline",
		Namespace: "",
	})
	assert.Nil(t, err)

	pipelineServer := createPipelineServer(resourceManager, nil)

	md := metadata.New(map[string]string{common.GoogleIAPUserIdentityHeader: common.GoogleIAPUserIdentityPrefix + "user@google.com"})
	ctx := metadata.NewIncomingContext(context.Background(), md)

	// GET on shared pipeline should still be allowed even for unauthorized user
	err = pipelineServer.canAccessPipeline(ctx, pipeline.UUID, &authorizationv1.ResourceAttributes{Verb: common.RbacResourceVerbGet})
	assert.Nil(t, err)

	// LIST on shared pipeline should still be allowed even for unauthorized user
	err = pipelineServer.canAccessPipeline(ctx, "", &authorizationv1.ResourceAttributes{Verb: common.RbacResourceVerbList})
	assert.Nil(t, err)
}

// Creating a version is authorized against the parent pipeline. The version
// name is chosen by the caller and must not be the name the access review is
// evaluated for, otherwise a create grant limited by resourceNames to one
// pipeline would extend to every pipeline in the namespace.
func TestCreatePipelineVersion_AuthorizesParentPipelineName(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")

	httpServer := httptest.NewServer(http.FileServer(http.Dir("test")))
	defer httpServer.Close()
	initEnvVars()
	clientManager := resource.NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	grantedName := "scratch"
	reviewClient := &recordingSubjectAccessReviewClient{
		authorize: func(attributes authorizationv1.ResourceAttributes) bool {
			return attributes.Verb == common.RbacResourceVerbCreate && attributes.Namespace == "team-a" && attributes.Name == grantedName
		},
	}
	clientManager.SubjectAccessReviewClientFake = reviewClient
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	defer clientManager.Close()

	pipeline, err := resourceManager.CreatePipeline(&model.Pipeline{Name: "production", Namespace: "team-a"})
	assert.Nil(t, err)

	pipelineServer := createPipelineServer(resourceManager, httpServer.Client())

	md := metadata.New(map[string]string{common.GoogleIAPUserIdentityHeader: common.GoogleIAPUserIdentityPrefix + "user@google.com"})
	ctx := metadata.NewIncomingContext(context.Background(), md)

	request := func(versionName string) *apiv2.CreatePipelineVersionRequest {
		return &apiv2.CreatePipelineVersionRequest{
			PipelineId: pipeline.UUID,
			PipelineVersion: &apiv2.PipelineVersion{
				PipelineId: pipeline.UUID,
				Name:       versionName,
				PackageUrl: &apiv2.Url{PipelineUrl: httpServer.URL + "/arguments-parameters.yaml"},
			},
		}
	}

	// A version named after the granted resource name does not grant access to another pipeline.
	_, err = pipelineServer.CreatePipelineVersion(ctx, request("scratch"))
	assert.NotNil(t, err)
	assert.True(t, util.IsUserErrorCodeMatch(err, codes.PermissionDenied))
	if assert.Len(t, reviewClient.requests, 1) {
		assert.Equal(t, "team-a", reviewClient.requests[0].Namespace)
		assert.Equal(t, "production", reviewClient.requests[0].Name)
		assert.Equal(t, common.RbacResourceVerbCreate, reviewClient.requests[0].Verb)
		assert.Equal(t, common.RbacResourceTypePipelines, reviewClient.requests[0].Resource)
	}
	_, err = resourceManager.GetDefaultPipelineVersion(pipeline.UUID)
	assert.NotNil(t, err)

	// A grant on the parent pipeline accepts versions regardless of the version name.
	grantedName = "production"
	reviewClient.requests = nil
	version, err := pipelineServer.CreatePipelineVersion(ctx, request("v2"))
	assert.Nil(t, err)
	if assert.NotNil(t, version) {
		assert.Equal(t, pipeline.UUID, version.GetPipelineId())
		assert.Equal(t, "v2", version.GetName())
	}
	if assert.Len(t, reviewClient.requests, 1) {
		assert.Equal(t, "production", reviewClient.requests[0].Name)
	}
}

type errorRoundTripper struct {
	err error
}

func (rt errorRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, rt.err
}

type countingPipelineStore struct {
	storage.PipelineStoreInterface
	getPipelineCalls        int
	getPipelineVersionCalls int
}

func (s *countingPipelineStore) GetPipeline(pipelineID string) (*model.Pipeline, error) {
	s.getPipelineCalls++
	return s.PipelineStoreInterface.GetPipeline(pipelineID)
}

func (s *countingPipelineStore) GetPipelineVersion(pipelineVersionID string) (*model.PipelineVersion, error) {
	s.getPipelineVersionCalls++
	return s.PipelineStoreInterface.GetPipelineVersion(pipelineVersionID)
}

func TestGetPipelineAndVersion_MultiUser_SingleLookup(t *testing.T) {
	viper.Set(common.MultiUserMode, "true")
	defer viper.Set(common.MultiUserMode, "false")

	md := metadata.New(map[string]string{common.GoogleIAPUserIdentityHeader: common.GoogleIAPUserIdentityPrefix + "user@google.com"})
	ctx := metadata.NewIncomingContext(context.Background(), md)

	clientManager := resource.NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
	defer clientManager.Close()
	countingStore := &countingPipelineStore{PipelineStoreInterface: clientManager.PipelineStore()}
	clientManager.SetPipelineStore(countingStore)
	resourceManager := resource.NewResourceManager(clientManager, &resource.ResourceManagerOptions{CollectMetrics: false})
	server := createPipelineServer(resourceManager, nil)

	p, pv, err := resourceManager.CreatePipelineAndPipelineVersion(
		&model.Pipeline{
			Name:        "single-lookup-pipeline",
			DisplayName: "single-lookup-pipeline",
			Namespace:   "ns1",
		},
		&model.PipelineVersion{
			Name:         "v1",
			DisplayName:  "v1",
			PipelineSpec: model.LargeText(testIRPipeline),
			Status:       model.PipelineVersionReady,
		},
	)
	require.NoError(t, err)

	countingStore.getPipelineCalls = 0
	countingStore.getPipelineVersionCalls = 0
	gotPipeline, err := server.GetPipeline(ctx, &apiv2.GetPipelineRequest{PipelineId: p.UUID})
	require.NoError(t, err)
	assert.Equal(t, p.UUID, gotPipeline.GetPipelineId())
	assert.Equal(t, 1, countingStore.getPipelineCalls, "expected exactly 1 pipeline DB lookup on authorized GetPipeline")

	countingStore.getPipelineCalls = 0
	countingStore.getPipelineVersionCalls = 0
	gotVersion, err := server.GetPipelineVersion(ctx, &apiv2.GetPipelineVersionRequest{
		PipelineId:        p.UUID,
		PipelineVersionId: pv.UUID,
	})
	require.NoError(t, err)
	assert.Equal(t, pv.UUID, gotVersion.GetPipelineVersionId())
	assert.Equal(t, 1, countingStore.getPipelineVersionCalls, "expected exactly 1 pipeline version DB lookup on authorized GetPipelineVersion")
	assert.Equal(t, 1, countingStore.getPipelineCalls, "expected exactly 1 parent pipeline DB lookup on authorized GetPipelineVersion")
}

func TestPipelineDownloadKeepsURLCredentialsOutOfMetadataAndErrors(t *testing.T) {
	files := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/empty.yaml":
			w.WriteHeader(http.StatusOK)
		case "/valid.yaml":
			if r.URL.Query().Get("token") != "private-marker" {
				http.Error(w, "missing query", http.StatusBadRequest)
				return
			}
			_, _ = io.WriteString(w, testIRPipeline)
		default:
			http.NotFound(w, r)
		}
	}))
	defer files.Close()
	base := strings.Replace(files.URL, "http://", "http://user:private-marker@", 1)
	for _, test := range []struct {
		name, location string
		client         *http.Client
	}{
		{"bad URL", "http://user:private-marker@%zz/invalid.yaml", files.Client()},
		{"download error", base + "/unavailable.yaml?token=private-marker", &http.Client{Transport: errorRoundTripper{err: fmt.Errorf("transport error")}}},
		{"HTTP error", base + "/missing.yaml?token=private-marker", files.Client()},
		{"empty download", base + "/empty.yaml", files.Client()},
		{"success", base + "/valid.yaml?token=private-marker#fragment", files.Client()},
	} {
		t.Run(test.name, func(t *testing.T) {
			clients := resource.NewFakeClientManagerOrFatal(util.NewFakeTimeForEpoch())
			defer clients.Close()
			manager := resource.NewResourceManager(clients, &resource.ResourceManagerOptions{})
			server := createPipelineServer(manager, test.client)
			pkg := &apiv2.Url{PipelineUrl: test.location}
			got, err := server.CreatePipelineAndVersion(t.Context(), &apiv2.CreatePipelineAndVersionRequest{
				Pipeline: &apiv2.Pipeline{}, PipelineVersion: &apiv2.PipelineVersion{PackageUrl: pkg},
			})
			if test.name == "success" {
				require.NoError(t, err)
				require.Equal(t, "valid.yaml", got.GetName())
				version, err := manager.GetDefaultPipelineVersion(got.GetPipelineId())
				require.NoError(t, err)
				require.Equal(t, files.URL+"/valid.yaml", string(version.PipelineSpecURI))
				return
			}
			require.Error(t, err)
			if test.name == "empty download" {
				assert.ErrorContains(t, err, "empty")
			}
			assert.NotContains(t, fmt.Sprintf("%+v", err), "private-marker")
			_, err = server.CreatePipelineVersion(t.Context(), &apiv2.CreatePipelineVersionRequest{
				PipelineId:      DefaultFakeIDOne,
				PipelineVersion: &apiv2.PipelineVersion{PipelineId: DefaultFakeIDOne, Name: "v1", PackageUrl: pkg},
			})
			require.Error(t, err)
			if test.name == "empty download" {
				assert.ErrorContains(t, err, "empty")
			}
			assert.NotContains(t, fmt.Sprintf("%+v", err), "private-marker")
		})
	}
}

func TestPipelineBareQueryFilename(t *testing.T) {
	for _, query := range []string{"spec.yaml", "/files/spec.yaml", "file=spec.yaml"} {
		t.Run(query, func(t *testing.T) {
			files := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, query, r.URL.RawQuery)
				_, _ = io.WriteString(w, testIRPipeline)
			}))
			defer files.Close()
			clients := resource.NewFakeClientManagerOrFatalV2()
			defer clients.Close()
			manager := resource.NewResourceManager(clients, &resource.ResourceManagerOptions{})
			server := createPipelineServer(manager, files.Client())
			source := files.URL + "/download"
			pkg := &apiv2.Url{PipelineUrl: source + "?" + query}
			t.Run("pipeline and version", func(t *testing.T) {
				parent, err := server.CreatePipelineAndVersion(t.Context(), &apiv2.CreatePipelineAndVersionRequest{
					Pipeline: &apiv2.Pipeline{}, PipelineVersion: &apiv2.PipelineVersion{PackageUrl: pkg},
				})
				require.NoError(t, err)
				require.Equal(t, "download", parent.GetName())
				stored, err := manager.GetDefaultPipelineVersion(parent.GetPipelineId())
				require.NoError(t, err)
				require.Equal(t, source, string(stored.PipelineSpecURI))
			})
			t.Run("version", func(t *testing.T) {
				parent, err := manager.CreatePipeline(&model.Pipeline{Name: "existing"})
				require.NoError(t, err)
				version, err := server.CreatePipelineVersion(t.Context(), &apiv2.CreatePipelineVersionRequest{
					PipelineId:      parent.UUID,
					PipelineVersion: &apiv2.PipelineVersion{PipelineId: parent.UUID, Name: "v1", PackageUrl: pkg},
				})
				require.NoError(t, err)
				stored, err := manager.GetPipelineVersion(version.GetPipelineVersionId())
				require.NoError(t, err)
				require.Equal(t, source, string(stored.PipelineSpecURI))
			})
		})
	}
}

func TestPipelineBareQueryHintPrecedence(t *testing.T) {
	for _, raw := range []string{"/package.zip?spec.yaml", "/download?spec.yaml=other", "/download?spec.yaml.txt"} {
		source, err := url.Parse(raw)
		require.NoError(t, err)
		require.False(t, queryNamesPipelineSpec(source), raw)
	}
	source, err := url.Parse("/download?dir%2Fspec.json")
	require.NoError(t, err)
	require.True(t, queryNamesPipelineSpec(source))
	for _, format := range []string{"zip", "tgz"} {
		packed := sizeLimitedPackage(t, format, "pipeline.yaml", []byte(testIRPipeline))
		got, err := readPipelineFileWithConfiguredLimits("download", bytes.NewReader(packed), true)
		require.NoError(t, err)
		require.Equal(t, testIRPipeline, string(got))
	}
}
