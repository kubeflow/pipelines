// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/kubeflow/pipelines/backend/src/v2/component"
	"github.com/kubeflow/pipelines/backend/src/v2/objectstore"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime"
	"gocloud.dev/blob"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

// Each attempt has a directory under the staging root:
//
//	<attempt id>/request.json  what Wait needs to collect outputs after a restart
//	<attempt id>/root/...      host copy of the container directories that hold
//	                           the attempt's inputs and outputs, bind-mounted at
//	                           the same paths inside the container
const (
	requestFileName  = "request.json"
	mirrorDirectory  = "root"
	fileURIPrefix    = "file://"
	publishAttempts  = 3
	publishRetryWait = time.Second
)

// safeAttemptID restricts attempt IDs to what is valid both as a directory
// name and as part of a container name.
var safeAttemptID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// metricsSchemaTitles are artifact types whose content is only metadata.
var metricsSchemaTitles = map[string]bool{
	"system.Metrics":                     true,
	"system.ClassificationMetrics":       true,
	"system.SlicedClassificationMetrics": true,
}

// stagedRequest is the part of a request that outlives Submit.
type stagedRequest struct {
	ExecutorInput        json.RawMessage  `json:"executorInput"`
	OutputParameterTypes map[string]int32 `json:"outputParameterTypes"`
}

func (e *Executor) attemptDirectory(identity runtime.TaskAttemptIdentity) string {
	return filepath.Join(e.stagingRoot, identity.AttemptID)
}

// hostPath returns where a container path is staged on the host.
func (e *Executor) hostPath(identity runtime.TaskAttemptIdentity, containerPath string) string {
	return filepath.Join(e.attemptDirectory(identity), mirrorDirectory, filepath.FromSlash(containerPath))
}

// containerView returns the executor input as the container must see it.
//
// A file:// artifact URI becomes its plain path, mounted at that same path
// in the container: the KFP SDK derives an artifact's local path from its URI
// and only treats a URI without a scheme as already local. CustomPath carries
// the same path for this process's own placeholder resolution.
func containerView(executorInput *pipelinespec.ExecutorInput) *pipelinespec.ExecutorInput {
	view := proto.Clone(executorInput).(*pipelinespec.ExecutorInput)
	for _, lists := range []map[string]*pipelinespec.ArtifactList{view.GetInputs().GetArtifacts(), view.GetOutputs().GetArtifacts()} {
		for _, list := range lists {
			for _, artifact := range list.GetArtifacts() {
				if localPath, isFile := strings.CutPrefix(artifact.GetUri(), fileURIPrefix); isFile {
					artifact.Uri = localPath
					artifact.CustomPath = &localPath
				}
			}
		}
	}
	return view
}

// artifactContainerPath returns where an artifact's content lives inside the
// container, or "" when its URI has no local representation.
func artifactContainerPath(viewArtifact *pipelinespec.RuntimeArtifact) string {
	if viewArtifact.GetCustomPath() != "" {
		return viewArtifact.GetCustomPath()
	}
	localPath, err := component.LocalPathForURI(viewArtifact.GetUri())
	if err != nil {
		return ""
	}
	return localPath
}

// openArtifactBucket opens the bucket holding uri and returns the key of uri
// within it.
func openArtifactBucket(ctx context.Context, uri string) (*blob.Bucket, string, error) {
	prefix, key, err := objectstore.SplitObjectURI(uri)
	if err != nil {
		return nil, "", err
	}
	config, err := objectstore.ParseBucketPathToConfig(prefix)
	if err != nil {
		return nil, "", err
	}
	bucket, err := objectstore.OpenBucket(ctx, nil, "", config, nil)
	if err != nil {
		return nil, "", err
	}
	return bucket, key, nil
}

// stage prepares the attempt's host files and returns the container to run.
// Its errors carry a terminal failure condition: nothing has been launched.
func (e *Executor) stage(ctx context.Context, request runtime.TaskExecutionRequest) (ContainerSpec, error) {
	identity := request.Identity
	if !safeAttemptID.MatchString(identity.AttemptID) {
		return ContainerSpec{}, failed(runtime.FatalInfrastructureFailure, fmt.Errorf("attempt ID %q is not usable as a directory and container name; use letters, digits, '_', '.' and '-'", identity.AttemptID))
	}
	if len(request.Container.GetCommand()) == 0 {
		return ContainerSpec{}, failed(runtime.FatalInfrastructureFailure, errors.New("the component has no command; the Docker executor does not run an image's default entrypoint"))
	}
	// A previous submission may have been interrupted while staging.
	if err := os.RemoveAll(e.attemptDirectory(identity)); err != nil {
		return ContainerSpec{}, failed(runtime.RetryableInfrastructureFailure, err)
	}

	view := containerView(request.ExecutorInput)
	mountDirectories := map[string]bool{}
	if outputFile := view.GetOutputs().GetOutputFile(); outputFile != "" {
		mountDirectories[path.Dir(outputFile)] = true
	}
	for _, parameter := range view.GetOutputs().GetParameters() {
		mountDirectories[path.Dir(parameter.GetOutputFile())] = true
	}
	for name, list := range view.GetOutputs().GetArtifacts() {
		for _, artifact := range list.GetArtifacts() {
			containerPath := artifactContainerPath(artifact)
			if containerPath == "" {
				return ContainerSpec{}, failed(runtime.FatalInfrastructureFailure, fmt.Errorf("output artifact %q has URI %q, which has no local path; use a file://, s3://, minio:// or gs:// pipeline root", name, artifact.GetUri()))
			}
			mountDirectories[path.Dir(containerPath)] = true
		}
	}
	for name, list := range request.ExecutorInput.GetInputs().GetArtifacts() {
		for index, artifact := range list.GetArtifacts() {
			containerPath := artifactContainerPath(view.GetInputs().GetArtifacts()[name].GetArtifacts()[index])
			if containerPath == "" {
				// As in the launcher, an input stored elsewhere is passed by
				// URI only.
				continue
			}
			mountDirectories[path.Dir(containerPath)] = true
			if err := e.download(ctx, artifact.GetUri(), e.hostPath(identity, containerPath)); err != nil {
				return ContainerSpec{}, failed(runtime.RetryableInfrastructureFailure, fmt.Errorf("failed to stage input artifact %q from %q: %w", name, artifact.GetUri(), err))
			}
		}
	}

	mounts, err := e.mounts(identity, mountDirectories)
	if err != nil {
		return ContainerSpec{}, err
	}
	command, args, err := component.CompileCmdAndArgs(view, request.Container.GetCommand()[0], append(append([]string{}, request.Container.GetCommand()[1:]...), request.Container.GetArgs()...))
	if err != nil {
		return ContainerSpec{}, failed(runtime.FatalInfrastructureFailure, err)
	}
	limits, err := limitsOf(view, request.Container.GetResources())
	if err != nil {
		return ContainerSpec{}, failed(runtime.FatalInfrastructureFailure, err)
	}
	env := map[string]string{}
	for _, variable := range request.Container.GetEnv() {
		env[variable.GetName()] = variable.GetValue()
	}
	if err := e.writeRequest(request); err != nil {
		return ContainerSpec{}, failed(runtime.RetryableInfrastructureFailure, err)
	}
	return ContainerSpec{
		Identity: identity,
		Image:    request.Container.GetImage(),
		Command:  append([]string{command}, args...),
		Env:      env,
		Mounts:   mounts,
		Limits:   limits,
	}, nil
}

// mounts creates the host copy of each container directory and returns the
// bind mounts for the outermost ones.
func (e *Executor) mounts(identity runtime.TaskAttemptIdentity, containerDirectories map[string]bool) ([]Mount, error) {
	directories := make([]string, 0, len(containerDirectories))
	for directory := range containerDirectories {
		cleaned := path.Clean(directory)
		if !path.IsAbs(cleaned) || cleaned == "/" {
			return nil, failed(runtime.FatalInfrastructureFailure, fmt.Errorf("cannot mount container directory %q; inputs and outputs must be in a subdirectory of an absolute path", directory))
		}
		directories = append(directories, cleaned)
	}
	sort.Strings(directories)
	var mounts []Mount
	for _, directory := range directories {
		host := e.hostPath(identity, directory)
		if err := os.MkdirAll(host, 0o777); err != nil {
			return nil, failed(runtime.RetryableInfrastructureFailure, err)
		}
		// The component may run as any user, so the directory must be
		// writable regardless of this process's umask.
		if err := os.Chmod(host, 0o777); err != nil {
			return nil, failed(runtime.RetryableInfrastructureFailure, err)
		}
		// Sorted order puts a parent before its children, which its mount
		// already covers.
		if len(mounts) > 0 && strings.HasPrefix(directory, mounts[len(mounts)-1].ContainerPath+"/") {
			continue
		}
		mounts = append(mounts, Mount{HostPath: host, ContainerPath: directory})
	}
	return mounts, nil
}

func (e *Executor) download(ctx context.Context, uri, destination string) error {
	bucket, key, err := openArtifactBucket(ctx, uri)
	if err != nil {
		return err
	}
	defer bucket.Close()
	return objectstore.DownloadBlob(ctx, bucket, destination, key)
}

func (e *Executor) writeRequest(request runtime.TaskExecutionRequest) error {
	executorInput, err := protojson.Marshal(request.ExecutorInput)
	if err != nil {
		return err
	}
	staged := stagedRequest{ExecutorInput: executorInput, OutputParameterTypes: map[string]int32{}}
	for name, parameterType := range request.OutputParameterTypes {
		staged.OutputParameterTypes[name] = int32(parameterType)
	}
	content, err := json.Marshal(staged)
	if err != nil {
		return err
	}
	directory := e.attemptDirectory(request.Identity)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	// Rename so that a crash never leaves a partial file for Wait to read.
	temporary := filepath.Join(directory, requestFileName+".tmp")
	if err := os.WriteFile(temporary, content, 0o600); err != nil {
		return err
	}
	return os.Rename(temporary, filepath.Join(directory, requestFileName))
}

func (e *Executor) readRequest(identity runtime.TaskAttemptIdentity) (*pipelinespec.ExecutorInput, map[string]pipelinespec.ParameterType_ParameterTypeEnum, error) {
	content, err := os.ReadFile(filepath.Join(e.attemptDirectory(identity), requestFileName))
	if err != nil {
		return nil, nil, err
	}
	var staged stagedRequest
	if err := json.Unmarshal(content, &staged); err != nil {
		return nil, nil, err
	}
	executorInput := &pipelinespec.ExecutorInput{}
	if err := protojson.Unmarshal(staged.ExecutorInput, executorInput); err != nil {
		return nil, nil, err
	}
	types := map[string]pipelinespec.ParameterType_ParameterTypeEnum{}
	for name, parameterType := range staged.OutputParameterTypes {
		types[name] = pipelinespec.ParameterType_ParameterTypeEnum(parameterType)
	}
	return executorInput, types, nil
}

func failure(condition runtime.FailureCondition, format string, arguments ...any) (runtime.TaskExecutionResult, error) {
	return runtime.TaskExecutionResult{Failure: &runtime.TaskFailure{Condition: condition, Message: fmt.Sprintf(format, arguments...)}}, nil
}

// collect reads the outputs of a container that exited successfully and
// publishes its artifacts.
func (e *Executor) collect(ctx context.Context, identity runtime.TaskAttemptIdentity) (runtime.TaskExecutionResult, error) {
	executorInput, parameterTypes, err := e.readRequest(identity)
	if err != nil {
		return failure(runtime.FatalInfrastructureFailure, "the staged request of attempt %q is unreadable, so its outputs cannot be collected: %v", identity.AttemptID, err)
	}
	view := containerView(executorInput)

	reported := &pipelinespec.ExecutorOutput{}
	if outputFile := view.GetOutputs().GetOutputFile(); outputFile != "" {
		content, err := os.ReadFile(e.hostPath(identity, outputFile))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			// Optional: components that report nothing do not write it.
		case err != nil:
			return failure(runtime.RetryableInfrastructureFailure, "failed to read the executor output file: %v", err)
		default:
			if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(content, reported); err != nil {
				return failure(runtime.InvalidDeclaredOutput, "the executor output file is not a valid ExecutorOutput: %v", err)
			}
		}
	}

	result := runtime.TaskExecutionResult{
		OutputParameters: map[string]*structpb.Value{},
		OutputArtifacts:  map[string]*pipelinespec.ArtifactList{},
	}
	for name, parameter := range view.GetOutputs().GetParameters() {
		// As in the launcher, the executor output file takes precedence.
		if value, ok := reported.GetParameterValues()[name]; ok {
			result.OutputParameters[name] = value
			continue
		}
		parameterType, ok := parameterTypes[name]
		if !ok {
			return failure(runtime.FatalInfrastructureFailure, "the request declares no type for output parameter %q", name)
		}
		text, err := os.ReadFile(e.hostPath(identity, parameter.GetOutputFile()))
		if err != nil {
			return failure(runtime.InvalidDeclaredOutput, "the component did not write output parameter %q to %q: %v", name, parameter.GetOutputFile(), err)
		}
		value, err := component.TextToPbValue(string(text), parameterType)
		if err != nil {
			return failure(runtime.InvalidDeclaredOutput, "output parameter %q is not a valid %s: %v", name, parameterType, err)
		}
		result.OutputParameters[name] = value
	}

	for name, list := range executorInput.GetOutputs().GetArtifacts() {
		published := &pipelinespec.ArtifactList{}
		for index, declared := range list.GetArtifacts() {
			artifact := proto.Clone(declared).(*pipelinespec.RuntimeArtifact)
			viewArtifact := view.GetOutputs().GetArtifacts()[name].GetArtifacts()[index]
			storedElsewhere := false
			if reportedList := reported.GetArtifacts()[name]; len(reportedList.GetArtifacts()) > index {
				update := proto.Clone(reportedList.GetArtifacts()[index]).(*pipelinespec.RuntimeArtifact)
				if update.GetCustomPath() != "" {
					return failure(runtime.InvalidDeclaredOutput, "output artifact %q sets custom_path, which the Docker executor does not support; write to the artifact's path instead", name)
				}
				// The component saw the container's view of the URI. Only a
				// different URI means it stored the artifact itself.
				if update.GetUri() == viewArtifact.GetUri() {
					update.Uri = ""
				}
				storedElsewhere = update.GetUri() != ""
				component.MergeRuntimeArtifacts(update, artifact)
			}
			if !storedElsewhere && !metricsSchemaTitles[artifact.GetType().GetSchemaTitle()] {
				staged := e.hostPath(identity, artifactContainerPath(viewArtifact))
				if _, err := os.Stat(staged); err != nil {
					return failure(runtime.InvalidDeclaredOutput, "declared output artifact %q is missing at %q", name, artifactContainerPath(viewArtifact))
				}
				if err := e.publish(ctx, staged, artifact.GetUri()); err != nil {
					// The computation succeeded; replaying it could repeat
					// its side effects, so this is never retried automatically.
					return failure(runtime.FatalInfrastructureFailure, "failed to publish output artifact %q to %q after %d attempts: %v", name, artifact.GetUri(), publishAttempts, err)
				}
			}
			published.Artifacts = append(published.Artifacts, artifact)
		}
		result.OutputArtifacts[name] = published
	}
	return result, nil
}

// publish uploads a staged artifact with a bounded number of attempts.
func (e *Executor) publish(ctx context.Context, staged, uri string) error {
	var lastErr error
	for attempt := 1; attempt <= publishAttempts; attempt++ {
		if attempt > 1 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(publishRetryWait):
			}
		}
		lastErr = func() error {
			bucket, key, err := openArtifactBucket(ctx, uri)
			if err != nil {
				return err
			}
			defer bucket.Close()
			return objectstore.UploadBlob(ctx, bucket, staged, key)
		}()
		if lastErr == nil {
			return nil
		}
	}
	return lastErr
}
