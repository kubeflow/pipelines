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
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"syscall"

	"github.com/golang/glog"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"google.golang.org/grpc/codes"
)

// Raw I/O errors may contain signed URLs or local paths. Log only the
// underlying error type and well-known causes.
func logPipelineReadError(err error) {
	cause := err
	var requestErr *url.Error
	if errors.As(err, &requestErr) {
		cause = requestErr.Err
	}
	var errno syscall.Errno
	switch {
	case errors.As(cause, &errno):
		glog.Errorf("Pipeline file read failed (%T): %v", cause, errno)
	case errors.Is(cause, io.ErrUnexpectedEOF):
		glog.Errorf("Pipeline file read failed: %v", io.ErrUnexpectedEOF)
	default:
		glog.Errorf("Pipeline file read failed (%T)", cause)
	}
}

func pipelineIOError(err error) error {
	if errors.Is(err, context.Canceled) {
		return util.NewPublicStatusError(codes.Canceled, "Pipeline file read canceled")
	}
	logPipelineReadError(err)
	var networkErr net.Error
	if errors.As(err, &networkErr) && networkErr.Timeout() {
		return util.NewPublicStatusError(codes.DeadlineExceeded, "Reading the pipeline file timed out. Retry later")
	}
	return util.NewPublicStatusError(codes.Internal, "Failed to read the pipeline file. Retry later")
}

func loadFile(fileReader io.Reader, MaxFileLength int) ([]byte, error) {
	limitedReader := io.LimitReader(fileReader, util.SaturatingAdd(int64(MaxFileLength), 1))
	pipelineFile, err := io.ReadAll(limitedReader)
	if err != nil {
		return nil, pipelineIOError(err)
	}
	if len(pipelineFile) > MaxFileLength {
		return nil, common.NewSizeLimitError("pipeline_upload", int64(MaxFileLength), common.MaxPipelineUploadBytesEnv)
	}
	return pipelineFile, nil
}

func isYamlFile(fileName string) bool {
	return strings.HasSuffix(fileName, ".yaml") || strings.HasSuffix(fileName, ".yml")
}

func isJSONFile(fileName string) bool {
	return strings.HasSuffix(fileName, ".json")
}

func isPipelineYamlFile(fileName string) bool {
	return fileName == "pipeline.yaml"
}

func isZipFile(compressedFile []byte) bool {
	return len(compressedFile) > 2 && compressedFile[0] == '\x50' && compressedFile[1] == '\x4B' // Signature of zip file is "PK"
}

func isCompressedTarballFile(compressedFile []byte) bool {
	return len(compressedFile) > 2 && compressedFile[0] == '\x1F' && compressedFile[1] == '\x8B'
}

func decompressPipelineTarball(compressedFile []byte, maxFileLength int) ([]byte, error) {
	gzipReader, err := gzip.NewReader(bytes.NewReader(compressedFile))
	if err != nil {
		return nil, util.NewInvalidInputErrorWithDetails(err, "Error extracting pipeline from the tarball file. Not a valid tarball file")
	}

	// Use the shared overflow-safe traversal budget for tar headers,
	// PAX/GNU metadata, and padding.
	traversalBudget := util.ArchiveTraversalBudget(int64(maxFileLength))
	limitedGzipReader := &io.LimitedReader{R: gzipReader, N: traversalBudget + 1}

	// New behavior: searching for the "pipeline.yaml" file.
	tarReader := tar.NewReader(limitedGzipReader)
	for {
		header, err := tarReader.Next()
		// Check exhaustion before any error branch: if the budget ran out,
		// tar may return io.EOF or a truncated-data error depending on alignment.
		if limitedGzipReader.N <= 0 {
			return nil, common.NewSizeLimitError("pipeline_archive_traversal", traversalBudget, common.MaxPipelineSpecBytesEnv)
		}
		if errors.Is(err, io.EOF) {
			tarReader = nil
			break
		}
		if err != nil {
			return nil, util.NewInvalidInputErrorWithDetails(err, "Error extracting pipeline from the tarball file. Not a valid tarball file")
		}
		if isPipelineYamlFile(header.Name) {
			// Found the pipeline file.
			break
		}
	}
	// Old behavior - taking the first file in the archive
	if tarReader == nil {
		// Resetting the reader
		gzipReader, err = gzip.NewReader(bytes.NewReader(compressedFile))
		if err != nil {
			return nil, util.NewInvalidInputErrorWithDetails(err, "Error extracting pipeline from the tarball file. Not a valid tarball file")
		}
		limitedGzipReader = &io.LimitedReader{R: gzipReader, N: traversalBudget + 1}
		tarReader = tar.NewReader(limitedGzipReader)
		header, err := tarReader.Next()
		// Check exhaustion before EOF
		if limitedGzipReader.N <= 0 {
			return nil, common.NewSizeLimitError("pipeline_archive_traversal", traversalBudget, common.MaxPipelineSpecBytesEnv)
		}
		if err != nil {
			return nil, util.NewInvalidInputErrorWithDetails(err, "Error extracting pipeline from the tarball file. Not a valid tarball file")
		}
		if !isYamlFile(header.Name) {
			return nil, util.NewInvalidInputError("Error extracting pipeline from the tarball file. Expecting a pipeline.yaml file inside the tarball. Got: %v", header.Name)
		}
	}

	limitedReader := io.LimitReader(tarReader, util.SaturatingAdd(int64(maxFileLength), 1))
	decompressedFile, err := io.ReadAll(limitedReader)

	// In the io.ReadAll case, we don't need to check traversal budget immediately because
	// io.LimitReader will prevent it from reading beyond maxFileLength+1.
	// But just in case gzip reader ran out during reading the file block itself:
	if limitedGzipReader.N <= 0 {
		return nil, common.NewSizeLimitError("pipeline_archive_traversal", traversalBudget, common.MaxPipelineSpecBytesEnv)
	}
	if err != nil {
		return nil, util.NewInvalidInputErrorWithDetails(err, "Error reading pipeline YAML from the tarball file")
	}
	if len(decompressedFile) > maxFileLength {
		return nil, common.NewSizeLimitError("pipeline_decompressed_spec", int64(maxFileLength), common.MaxPipelineSpecBytesEnv)
	}
	return decompressedFile, err
}

func decompressPipelineZip(compressedFile []byte, maxFileLength int) ([]byte, error) {
	reader, err := zip.NewReader(bytes.NewReader(compressedFile), int64(len(compressedFile)))
	if err != nil {
		return nil, util.NewInvalidInputErrorWithDetails(err, "Error extracting pipeline from the zip file. Not a valid zip file")
	}
	if len(reader.File) < 1 {
		return nil, util.NewInvalidInputError("Error extracting pipeline from the zip file. Empty zip file")
	}

	// Old behavior - taking the first file in the archive
	pipelineYamlFile := reader.File[0]
	// New behavior: searching for the "pipeline.yaml" file.
	for _, file := range reader.File {
		if isPipelineYamlFile(file.Name) {
			pipelineYamlFile = file
			break
		}
	}

	if !isYamlFile(pipelineYamlFile.Name) {
		return nil, util.NewInvalidInputError("Error extracting pipeline from the zip file. Expecting a pipeline.yaml file inside the zip. Got: %v", pipelineYamlFile.Name)
	}
	rc, err := pipelineYamlFile.Open()
	if err != nil {
		return nil, util.NewInvalidInputErrorWithDetails(err, "Error extracting pipeline from the zip file. Failed to read the content")
	}
	limitedReader := io.LimitReader(rc, util.SaturatingAdd(int64(maxFileLength), 1))
	decompressedFile, err := io.ReadAll(limitedReader)
	if err != nil {
		return nil, util.NewInvalidInputErrorWithDetails(err, "Error reading pipeline YAML from the zip file")
	}
	if len(decompressedFile) > maxFileLength {
		return nil, common.NewSizeLimitError("pipeline_decompressed_spec", int64(maxFileLength), common.MaxPipelineSpecBytesEnv)
	}
	return decompressedFile, err
}

func ReadPipelineFile(fileName string, fileReader io.Reader, MaxFileLength int) ([]byte, error) {
	return readPipelineFile(fileName, fileReader, MaxFileLength, MaxFileLength, false)
}

// ReadPipelineFileWithConfiguredLimits applies independent input and extracted
// specification ceilings to file uploads, URL imports, and bootstrap pipelines.
func ReadPipelineFileWithConfiguredLimits(fileName string, fileReader io.Reader) ([]byte, error) {
	return readPipelineFileWithConfiguredLimits(fileName, fileReader, false)
}

func readPipelineFileWithConfiguredLimits(fileName string, fileReader io.Reader, queryNamesSpec bool) ([]byte, error) {
	limits, err := common.GetPipelineSizeLimits()
	if err != nil {
		// The validation error names the setting without including its value.
		glog.Errorf("Invalid pipeline size limit configuration: %v", err)
		return nil, util.NewInternalServerError(err, "Invalid pipeline size limit configuration")
	}
	return readPipelineFile(fileName, fileReader, limits.UploadBytes, limits.SpecBytes, queryNamesSpec)
}

func readPipelineFile(fileName string, fileReader io.Reader, inputLimit, specLimit int, queryNamesSpec bool) ([]byte, error) {
	// Read file into size limited byte array.
	pipelineFileBytes, err := loadFile(fileReader, inputLimit)
	if err != nil {
		return nil, util.Wrap(err, "Error read pipeline file")
	}

	var processedFile []byte
	switch {
	case isYamlFile(fileName) || isJSONFile(fileName):
		processedFile = pipelineFileBytes
	case isZipFile(pipelineFileBytes):
		processedFile, err = decompressPipelineZip(pipelineFileBytes, specLimit)
	case isCompressedTarballFile(pipelineFileBytes):
		processedFile, err = decompressPipelineTarball(pipelineFileBytes, specLimit)
	case queryNamesSpec:
		// A query hint must not override an archive identified by its bytes.
		processedFile = pipelineFileBytes
	default:
		return nil, util.NewInvalidInputError("Unexpected pipeline file format. Support .zip, .tar.gz, .json or YAML")
	}
	if err != nil {
		return nil, util.Wrap(err, "Error decompress the pipeline file")
	}
	if len(processedFile) > specLimit {
		return nil, common.NewSizeLimitError("pipeline_spec", int64(specLimit), common.MaxPipelineSpecBytesEnv)
	}
	return processedFile, nil
}

func DecompressPipelineTarball(compressedFile []byte) ([]byte, error) {
	limits, err := common.GetPipelineSizeLimits()
	if err != nil {
		return nil, err
	}
	return decompressPipelineTarball(compressedFile, limits.SpecBytes)
}

func DecompressPipelineZip(compressedFile []byte) ([]byte, error) {
	limits, err := common.GetPipelineSizeLimits()
	if err != nil {
		return nil, err
	}
	return decompressPipelineZip(compressedFile, limits.SpecBytes)
}

// apiError is the error envelope used by native HTTP upload and streaming routes.
type apiError struct {
	ErrorMessage string `json:"error_message,omitempty"`
	ErrorDetails string `json:"error_details,omitempty"`
}

// A missing parent is a request error. A failed lookup says nothing about
// whether the parent exists. Keep the store diagnostics out of both responses.
func parentLookupError(parent string, err error) *util.UserError {
	if util.IsUserErrorCodeMatch(err, codes.NotFound) || util.IsUserErrorCodeMatch(err, codes.InvalidArgument) {
		return util.NewPublicStatusError(codes.InvalidArgument, fmt.Sprintf("Cannot find the parent %s. Check the %s ID", parent, parent))
	}
	glog.Errorf("Failed to read parent %s: %v", parent, err)
	code := codes.Internal
	if util.IsUserErrorCodeMatch(err, codes.Unavailable) {
		code = codes.Unavailable
	}
	return util.NewPublicStatusError(code, fmt.Sprintf("Failed to read the parent %s. Retry later", parent))
}
