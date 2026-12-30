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

package server

import (
	"errors"
	"testing"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/auth"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/kubeflow/pipelines/backend/src/apiserver/storage"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type reviewExperimentStore struct {
	storage.ExperimentStoreInterface
	err   error
	calls int
}

func (s *reviewExperimentStore) GetExperiment(id string) (*model.Experiment, error) {
	s.calls++
	if s.err != nil {
		return nil, s.err
	}
	return s.ExperimentStoreInterface.GetExperiment(id)
}

func TestOwnershipBoundCacheParentStatus(t *testing.T) {
	defer viper.Set(common.MultiUserMode, viper.Get(common.MultiUserMode))
	viper.Set(common.MultiUserMode, true)
	cause := errors.New("internal database message")
	for _, tc := range []struct {
		name     string
		err      error
		want     codes.Code
		httpCode int
	}{
		{"missing", util.NewResourceNotFoundError("parent", "unknown"), codes.InvalidArgument, 400},
		{"invalid", util.NewInvalidInputError("invalid reference"), codes.InvalidArgument, 400},
		{"outage", util.NewUnavailableServerError(cause, "db unavailable"), codes.Unavailable, 503},
		{"internal", util.NewInternalServerError(cause, "db query failed"), codes.Internal, 500},
		{"wrapped outage", util.Wrapf(util.NewUnavailableServerError(cause, "db unavailable"), "read %s", "parent"), codes.Unavailable, 503},
		{"untyped failure", cause, codes.Internal, 500},
	} {
		t.Run(tc.name+"/bound cached task", func(t *testing.T) {
			clients, _, run := initWithOneTimeRunV2(t)
			defer clients.Close()
			_, err := clients.DB().Exec("UPDATE run_details SET Namespace = '' WHERE UUID = ?", run.UUID)
			require.NoError(t, err)
			runs := &countingRunServerStore{RunStoreInterface: clients.RunStore()}
			parents := &reviewExperimentStore{ExperimentStoreInterface: clients.ExperimentStore(), err: tc.err}
			clients.SetRunStore(runs)
			clients.SetExperimentStore(parents)
			m := resource.NewResourceManager(clients, &resource.ResourceManagerOptions{})
			ctx := ctxWithUser()
			md, _ := metadata.FromIncomingContext(ctx)
			md = md.Copy()
			md.Set(auth.BoundRunIDMetadataKey, run.UUID)
			ctx = metadata.NewIncomingContext(ctx, md)
			_, err = createRunServer(m).FindCachedTask(ctx, &apiv2.FindCachedTaskRequest{Namespace: run.Namespace, CacheFingerprint: "cache-fp"})
			st := status.Convert(util.ToGRPCError(err))
			require.Equal(t, tc.want, st.Code())
			if tc.want == codes.InvalidArgument {
				require.Contains(t, st.Message(), "run ID")
			}
			require.NotContains(t, st.Message(), run.ExperimentId)
			require.NotContains(t, st.Proto().String(), cause.Error())
			require.Equal(t, 1, runs.getRunCalls)
			require.Empty(t, runs.hydrateTaskHistory)
			require.Equal(t, 1, parents.calls)
		})
	}
}
