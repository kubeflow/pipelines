// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package resource

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"

	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type authorizationStatusSAR struct {
	status authorizationv1.SubjectAccessReviewStatus
	err    error
}

func (c authorizationStatusSAR) Create(context.Context, *authorizationv1.SubjectAccessReview, metav1.CreateOptions) (*authorizationv1.SubjectAccessReview, error) {
	return &authorizationv1.SubjectAccessReview{Status: c.status}, c.err
}

func TestIsAuthorized_EvaluationErrorsFailClosedForOrdinaryResources(t *testing.T) {
	for _, mode := range []string{"enforce", "audit"} {
		for _, test := range []struct {
			name            string
			allowed, denied bool
			evaluationError string
			wantCode        codes.Code
		}{
			{name: "clean allow", allowed: true, wantCode: codes.OK},
			{name: "clean deny", denied: true, wantCode: codes.PermissionDenied},
			{name: "allow with evaluation error", allowed: true, evaluationError: "private-authorization-details", wantCode: codes.Internal},
			{name: "deny with evaluation error", denied: true, evaluationError: "private-authorization-details", wantCode: codes.Internal},
		} {
			t.Run(mode+"/"+test.name, func(t *testing.T) {
				configureWorkflowIdentityAuditTest(t, mode == "audit")
				store, manager, _ := initWithExperiment(t)
				defer store.Close()
				manager.subjectAccessReviewClient = authorizationStatusSAR{status: authorizationv1.SubjectAccessReviewStatus{
					Allowed: test.allowed, Denied: test.denied, EvaluationError: test.evaluationError,
				}}
				err := manager.IsAuthorized(multiUserContext(), &authorizationv1.ResourceAttributes{
					Namespace: "ns1", Verb: common.RbacResourceVerbCreate,
					Group: common.RbacPipelinesGroup, Resource: common.RbacResourceTypeRuns,
				})
				if test.wantCode == codes.OK {
					require.NoError(t, err)
					return
				}
				require.Error(t, err)
				assert.True(t, util.IsUserErrorCodeMatch(err, test.wantCode), "unexpected authorization error: %v", err)
				assert.NotContains(t, err.Error(), "private-authorization-details")
			})
		}
	}
}

func TestReviewAccessOmitsPrivateDetails(t *testing.T) {
	for _, tc := range []struct {
		code codes.Code
		err  error
	}{
		{codes.PermissionDenied, nil},
		{codes.Internal, errors.New("private-service-error")},
		{codes.Unavailable, fmt.Errorf("private-service-details: %w", context.DeadlineExceeded)},
		{codes.Unavailable, &net.DNSError{IsTimeout: true, Name: "private-host"}},
	} {
		t.Run(tc.code.String(), func(t *testing.T) {
			manager := ResourceManager{subjectAccessReviewClient: authorizationStatusSAR{
				status: authorizationv1.SubjectAccessReviewStatus{Reason: "private-review-reason"},
				err:    tc.err,
			}}
			err := manager.reviewAccess(context.Background(), "caller", &authorizationv1.ResourceAttributes{
				Verb: "get", Group: "pipelines.kubeflow.org", Resource: "runs", Name: "private-name", Namespace: "private-namespace",
			})
			require.Error(t, err)
			reply := status.Convert(util.ToGRPCError(err))
			require.Equal(t, tc.code, reply.Code())
			assert.NotContains(t, reply.Message(), "private-")
			for _, detail := range reply.Proto().GetDetails() {
				assert.NotContains(t, string(detail.Value), "private-")
			}
			manager.subjectAccessReviewClient = authorizationStatusSAR{status: authorizationv1.SubjectAccessReviewStatus{Allowed: true}}
			require.NoError(t, manager.reviewAccess(context.Background(), "caller", &authorizationv1.ResourceAttributes{Verb: "get", Resource: "runs"}))
		})
	}
}
