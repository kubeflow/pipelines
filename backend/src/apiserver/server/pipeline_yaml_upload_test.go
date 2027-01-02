// Copyright 2027 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"net/http"
	"testing"

	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestUploadYAMLExecutorsOnBothRoutes(t *testing.T) {
	clients, server := setupClientManagerAndServer()
	t.Cleanup(func() { require.NoError(t, clients.Close()) })
	doc := storedPipelineYAML(3)
	for _, tc := range []struct{ route, filename, id string }{
		{"/apis/v2/pipelines/upload", "pipeline.yaml", DefaultFakeUUID},
		{"/apis/v2/pipelines/upload_version?pipelineid=" + DefaultFakeUUID, "revision.yaml", fakeVersionUUID},
	} {
		upload := server.UploadPipeline
		if tc.id == fakeVersionUUID {
			server = updateClientManager(clients, util.NewFakeUUIDGeneratorOrFatal(tc.id, nil))
			upload = server.UploadPipelineVersion
		}
		buf, form := setupWriter("")
		setWriterWithBuffer("uploadfile", tc.filename, doc, form)
		response := uploadPipeline(tc.route, bytes.NewReader(buf.Bytes()), form, upload)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		stored, err := clients.PipelineStore().GetPipelineVersion(tc.id)
		require.NoError(t, err)
		got, err := YamlStringToPipelineSpecStruct(string(stored.PipelineSpec))
		require.NoError(t, err)
		require.True(t, proto.Equal(legacyYAMLStruct(t, doc), got), tc.route)
	}
}
