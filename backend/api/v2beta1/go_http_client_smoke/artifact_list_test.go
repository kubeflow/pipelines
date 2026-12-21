// Copyright 2026 The Kubeflow Authors
// Licensed under the Apache License, Version 2.0.

package go_http_client_smoke_test

import (
	"encoding/json"
	"testing"

	model "github.com/kubeflow/pipelines/backend/api/v2beta1/go_http_client/run_model"
	"github.com/stretchr/testify/require"
)

func TestArtifactListCompatibility(t *testing.T) {
	data, err := json.Marshal(model.V2beta1ArtifactList{ArtifactIds: []string{"123"}})
	require.NoError(t, err)
	require.JSONEq(t, `{"artifact_ids":["123"]}`, string(data))
}
