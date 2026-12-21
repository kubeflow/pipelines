// Copyright 2026 The Kubeflow Authors
// Licensed under the Apache License, Version 2.0.

package go_http_client_smoke_test

import (
	"testing"

	service "github.com/kubeflow/pipelines/backend/api/v2/go_http_client/artifact_client/artifact_service"
	legacy "github.com/kubeflow/pipelines/backend/api/v2beta1/go_http_client/artifact_client/artifact_service"
	"github.com/stretchr/testify/require"
)

func TestArtifactTaskFilterSourceCompatibility(t *testing.T) {
	for _, params := range []*service.ListArtifactTasksParams{
		service.NewListArtifactTasksParams(),
		legacy.NewListArtifactTasksParams(),
	} {
		params.WithArtifactIds([]string{"artifact"}).
			WithRunIds([]string{"run"}).
			WithTaskIds([]string{"task"})
		require.Equal(t, []string{"artifact"}, params.ArtifactIds)
		require.Equal(t, []string{"run"}, params.RunIds)
		require.Equal(t, []string{"task"}, params.TaskIds)
	}
}
