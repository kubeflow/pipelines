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

// Package staging keeps the files of task attempts on the host.
//
// Outputs are published only after the workload succeeded.
package staging

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/golang/glog"
	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/kubeflow/pipelines/backend/src/v2/component"
	"github.com/kubeflow/pipelines/backend/src/v2/objectstore"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime/workspace"
	"gocloud.dev/blob"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

// Each attempt has a directory under the area's root:
//
//	<attempt id>/request.json  what Collect needs after a restart
//	<attempt id>/root/...      the directories that hold the attempt's inputs
//	                           and outputs, each at the path it has in the
//	                           request
const (
	requestFileName  = "request.json"
	mirrorDirectory  = "root"
	fileURIPrefix    = "file://"
	publishAttempts  = 3
	publishRetryWait = time.Second
)

// safeAttemptID allows only names valid for directories and containers.
var safeAttemptID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// metricsSchemaTitles are artifact types whose content is only metadata.
var metricsSchemaTitles = map[string]bool{
	"system.Metrics":                     true,
	"system.ClassificationMetrics":       true,
	"system.SlicedClassificationMetrics": true,
}

// stagedRequest is the part of a request that outlives its submission.
type stagedRequest struct {
	ExecutorInput        json.RawMessage  `json:"executorInput"`
	OutputParameterTypes map[string]int32 `json:"outputParameterTypes"`
	// WorkspaceHostPath is the workspace's host directory, if used.
	WorkspaceHostPath string `json:"workspaceHostPath,omitempty"`
}

// Area holds the files of task attempts under one host directory.
type Area struct {
	root    string
	inPlace bool
}

// New returns the area under root, an absolute host directory.
//
// With inPlace the workload is a host process, and its executor input names
// host paths. Otherwise the executor must show each staged directory at its
// path in the request.
func New(root string, inPlace bool) (*Area, error) {
	if !filepath.IsAbs(root) {
		return nil, fmt.Errorf("staging root %q is not an absolute path; specify an absolute host directory", root)
	}
	return &Area{root: filepath.Clean(root), inPlace: inPlace}, nil
}

// Create makes the area's root directory.
func (a *Area) Create() error {
	if err := os.MkdirAll(a.root, 0o700); err != nil {
		return fmt.Errorf("failed to create staging root %q; check its permissions: %w", a.root, err)
	}
	return nil
}

// AttemptDirectory returns the directory of one attempt.
func (a *Area) AttemptDirectory(identity runtime.TaskAttemptIdentity) string {
	return filepath.Join(a.root, identity.AttemptID)
}

// Discard removes an attempt's staged files. An invalid attempt ID could name a
// directory outside the area, so nothing is removed for it.
func (a *Area) Discard(identity runtime.TaskAttemptIdentity) error {
	if !safeAttemptID.MatchString(identity.AttemptID) {
		return nil
	}
	return os.RemoveAll(a.AttemptDirectory(identity))
}

// HostPath returns where a path of the request is staged on the host.
func (a *Area) HostPath(identity runtime.TaskAttemptIdentity, requestPath string) string {
	// Clean it as an absolute path first, so that ".." cannot escape.
	return filepath.Join(a.AttemptDirectory(identity), mirrorDirectory, filepath.FromSlash(path.Clean("/"+requestPath)))
}

// climbs reports whether a path has a ".." segment, which would mean different
// places to the workload and to this process.
func climbs(requestPath string) bool {
	return slices.Contains(strings.Split(requestPath, "/"), "..")
}

// Directory is a staged directory and the path it has in the request.
type Directory struct {
	HostPath    string
	RequestPath string
}

// Prepared is an attempt whose files are staged.
type Prepared struct {
	// ExecutorInput is the executor input as the workload must see it.
	ExecutorInput *pipelinespec.ExecutorInput
	// Command is the resolved command and arguments.
	Command []string
	// Directories are the outermost staged directories. Unless the workload
	// runs in place, each must be visible at its RequestPath.
	Directories []Directory
}

func failed(condition runtime.FailureCondition, err error) error {
	return &runtime.ExecutionError{Condition: condition, Err: err}
}

// requestView returns the executor input with artifacts addressed by path.
//
// The SDK only treats URIs without a scheme as local, so file:// URIs become
// plain paths. CustomPath is set for resolving placeholders here.
func requestView(executorInput *pipelinespec.ExecutorInput) *pipelinespec.ExecutorInput {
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

// workloadView returns the executor input as the workload sees it: with the
// request's paths, or the staged ones if it runs in place.
//
// workspace is the workspace's host directory, or "". It replaces the mount
// path for workloads that run in place.
func (a *Area) workloadView(identity runtime.TaskAttemptIdentity, executorInput *pipelinespec.ExecutorInput, workspace string) *pipelinespec.ExecutorInput {
	view := requestView(executorInput)
	if !a.inPlace {
		return view
	}
	if workspace != "" {
		for name, value := range view.GetInputs().GetParameterValues() {
			view.Inputs.ParameterValues[name] = replaceInStrings(value, component.WorkspaceMountPath, workspace)
		}
	}
	if outputs := view.GetOutputs(); outputs != nil {
		if outputs.GetOutputFile() != "" {
			outputs.OutputFile = a.HostPath(identity, outputs.GetOutputFile())
		}
		for _, parameter := range outputs.GetParameters() {
			parameter.OutputFile = a.HostPath(identity, parameter.GetOutputFile())
		}
	}
	for _, lists := range []map[string]*pipelinespec.ArtifactList{view.GetInputs().GetArtifacts(), view.GetOutputs().GetArtifacts()} {
		for _, list := range lists {
			for _, artifact := range list.GetArtifacts() {
				requestPath := artifactRequestPath(artifact)
				if requestPath == "" {
					continue
				}
				staged := a.HostPath(identity, requestPath)
				artifact.Uri = staged
				artifact.CustomPath = &staged
			}
		}
	}
	return view
}

// replaceInStrings replaces old with new in every string within value.
func replaceInStrings(value *structpb.Value, old, new string) *structpb.Value {
	switch kind := value.GetKind().(type) {
	case *structpb.Value_StringValue:
		return structpb.NewStringValue(strings.ReplaceAll(kind.StringValue, old, new))
	case *structpb.Value_ListValue:
		replaced := &structpb.ListValue{}
		for _, element := range kind.ListValue.GetValues() {
			replaced.Values = append(replaced.Values, replaceInStrings(element, old, new))
		}
		return structpb.NewListValue(replaced)
	case *structpb.Value_StructValue:
		replaced := &structpb.Struct{Fields: map[string]*structpb.Value{}}
		for name, field := range kind.StructValue.GetFields() {
			replaced.Fields[name] = replaceInStrings(field, old, new)
		}
		return structpb.NewStructValue(replaced)
	default:
		return value
	}
}

// artifactRequestPath returns an artifact's local path, or "" if its URI has
// none.
func artifactRequestPath(viewArtifact *pipelinespec.RuntimeArtifact) string {
	if viewArtifact.GetCustomPath() != "" {
		return viewArtifact.GetCustomPath()
	}
	localPath, err := component.LocalPathForURI(viewArtifact.GetUri())
	if err != nil {
		return ""
	}
	return localPath
}

// openArtifactBucket opens uri's bucket and returns its key.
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

// Prepare stages files and resolves the command. Errors are terminal: nothing
// was launched.
func (a *Area) Prepare(ctx context.Context, request runtime.TaskExecutionRequest) (Prepared, error) {
	identity := request.Identity
	if !safeAttemptID.MatchString(identity.AttemptID) {
		return Prepared{}, failed(runtime.FatalInfrastructureFailure, fmt.Errorf("attempt ID %q is not usable as a directory and container name; use letters, digits, '_', '.' and '-'", identity.AttemptID))
	}
	if len(request.Container.GetCommand()) == 0 {
		return Prepared{}, failed(runtime.FatalInfrastructureFailure, errors.New("the component has no command; an image's default entrypoint is not run"))
	}
	workspacePath := ""
	if request.Workspace != nil {
		var err error
		if workspacePath, err = workspace.HostPath(request.Workspace); err != nil {
			return Prepared{}, failed(runtime.FatalInfrastructureFailure, err)
		}
	}
	// A previous submission may have been interrupted while staging.
	if err := os.RemoveAll(a.AttemptDirectory(identity)); err != nil {
		return Prepared{}, failed(runtime.RetryableInfrastructureFailure, err)
	}

	view := requestView(request.ExecutorInput)
	requestDirectories := map[string]bool{}
	if outputFile := view.GetOutputs().GetOutputFile(); outputFile != "" {
		requestDirectories[path.Dir(outputFile)] = true
	}
	for _, parameter := range view.GetOutputs().GetParameters() {
		requestDirectories[path.Dir(parameter.GetOutputFile())] = true
	}
	for name, list := range view.GetOutputs().GetArtifacts() {
		for _, artifact := range list.GetArtifacts() {
			requestPath := artifactRequestPath(artifact)
			if requestPath == "" {
				return Prepared{}, failed(runtime.FatalInfrastructureFailure, fmt.Errorf("output artifact %q has URI %q, which has no local path; use a file://, s3://, minio:// or gs:// pipeline root", name, artifact.GetUri()))
			}
			requestDirectories[path.Dir(requestPath)] = true
		}
	}
	for name, list := range request.ExecutorInput.GetInputs().GetArtifacts() {
		for index, artifact := range list.GetArtifacts() {
			requestPath := artifactRequestPath(view.GetInputs().GetArtifacts()[name].GetArtifacts()[index])
			if requestPath == "" {
				// As in the launcher, other inputs are passed by URI only.
				continue
			}
			// The pipeline chooses the URI, and this process does the download,
			// so check first.
			if climbs(requestPath) {
				return Prepared{}, failed(runtime.FatalInfrastructureFailure, fmt.Errorf("input artifact %q has URI %q, whose path contains \"..\"; use a URI without it", name, artifact.GetUri()))
			}
			requestDirectories[path.Dir(requestPath)] = true
			if err := download(ctx, artifact.GetUri(), a.HostPath(identity, requestPath)); err != nil {
				return Prepared{}, failed(runtime.RetryableInfrastructureFailure, fmt.Errorf("failed to stage input artifact %q from %q: %w", name, artifact.GetUri(), err))
			}
		}
	}

	directories, err := a.directories(identity, requestDirectories)
	if err != nil {
		return Prepared{}, err
	}
	if workspacePath != "" {
		// The workspace is shared by all tasks, not staged.
		directories = append(directories, Directory{HostPath: workspacePath, RequestPath: component.WorkspaceMountPath})
	}
	workload := a.workloadView(identity, request.ExecutorInput, workspacePath)
	command, args, err := component.CompileCmdAndArgs(workload, request.Container.GetCommand()[0], append(append([]string{}, request.Container.GetCommand()[1:]...), request.Container.GetArgs()...))
	if err != nil {
		return Prepared{}, failed(runtime.FatalInfrastructureFailure, err)
	}
	if err := a.writeRequest(request, workspacePath); err != nil {
		return Prepared{}, failed(runtime.RetryableInfrastructureFailure, err)
	}
	return Prepared{ExecutorInput: workload, Command: append([]string{command}, args...), Directories: directories}, nil
}

// directories creates the staged directories and returns the outermost ones.
func (a *Area) directories(identity runtime.TaskAttemptIdentity, requestDirectories map[string]bool) ([]Directory, error) {
	cleanedDirectories := make([]string, 0, len(requestDirectories))
	for directory := range requestDirectories {
		cleaned := path.Clean(directory)
		if !path.IsAbs(cleaned) || cleaned == "/" {
			return nil, failed(runtime.FatalInfrastructureFailure, fmt.Errorf("cannot stage directory %q; inputs and outputs must be in a subdirectory of an absolute path", directory))
		}
		cleanedDirectories = append(cleanedDirectories, cleaned)
	}
	sort.Strings(cleanedDirectories)
	var outermost []Directory
	for _, directory := range cleanedDirectories {
		host := a.HostPath(identity, directory)
		if err := os.MkdirAll(host, 0o777); err != nil {
			return nil, failed(runtime.RetryableInfrastructureFailure, err)
		}
		// The component may run as any user, whatever the umask.
		if err := os.Chmod(host, 0o777); err != nil {
			return nil, failed(runtime.RetryableInfrastructureFailure, err)
		}
		// Parents sort before the children they cover.
		if len(outermost) > 0 && strings.HasPrefix(directory, outermost[len(outermost)-1].RequestPath+"/") {
			continue
		}
		outermost = append(outermost, Directory{HostPath: host, RequestPath: directory})
	}
	return outermost, nil
}

func download(ctx context.Context, uri, destination string) error {
	bucket, key, err := openArtifactBucket(ctx, uri)
	if err != nil {
		return err
	}
	defer bucket.Close()
	return objectstore.DownloadBlob(ctx, bucket, destination, key)
}

func (a *Area) writeRequest(request runtime.TaskExecutionRequest, workspacePath string) error {
	executorInput, err := protojson.Marshal(request.ExecutorInput)
	if err != nil {
		return err
	}
	staged := stagedRequest{ExecutorInput: executorInput, OutputParameterTypes: map[string]int32{}, WorkspaceHostPath: workspacePath}
	for name, parameterType := range request.OutputParameterTypes {
		staged.OutputParameterTypes[name] = int32(parameterType)
	}
	content, err := json.Marshal(staged)
	if err != nil {
		return err
	}
	directory := a.AttemptDirectory(request.Identity)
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

func (a *Area) readRequest(identity runtime.TaskAttemptIdentity) (*pipelinespec.ExecutorInput, map[string]pipelinespec.ParameterType_ParameterTypeEnum, string, error) {
	content, err := os.ReadFile(filepath.Join(a.AttemptDirectory(identity), requestFileName))
	if err != nil {
		return nil, nil, "", err
	}
	var staged stagedRequest
	if err := json.Unmarshal(content, &staged); err != nil {
		return nil, nil, "", err
	}
	executorInput := &pipelinespec.ExecutorInput{}
	if err := protojson.Unmarshal(staged.ExecutorInput, executorInput); err != nil {
		return nil, nil, "", err
	}
	types := map[string]pipelinespec.ParameterType_ParameterTypeEnum{}
	for name, parameterType := range staged.OutputParameterTypes {
		types[name] = pipelinespec.ParameterType_ParameterTypeEnum(parameterType)
	}
	return executorInput, types, staged.WorkspaceHostPath, nil
}

func failure(condition runtime.FailureCondition, format string, arguments ...any) (runtime.TaskExecutionResult, error) {
	return runtime.TaskExecutionResult{Failure: &runtime.TaskFailure{Condition: condition, Message: fmt.Sprintf(format, arguments...)}}, nil
}

// Fetch copies a workload's file or directory to destination, which must not
// exist. The copy belongs to this user.
//
// It is for paths outside the staged directories, and files only the workload's
// user can read.
type Fetch func(ctx context.Context, workloadPath, destination string) error

// fetchedDirectory holds, in an attempt's directory, what Fetch copied.
const fetchedDirectory = "fetched"

// collection is one pass of Collect over an attempt's outputs.
type collection struct {
	area     *Area
	identity runtime.TaskAttemptIdentity
	fetch    Fetch
	// fetched counts the copies made, each of which gets a place of its own.
	fetched int
}

// copyOut fetches workloadPath and returns the copy's location.
func (c *collection) copyOut(ctx context.Context, workloadPath string) (string, error) {
	directory := filepath.Join(c.area.AttemptDirectory(c.identity), fetchedDirectory)
	if c.fetched == 0 {
		// Discard what an earlier collection fetched.
		if err := os.RemoveAll(directory); err != nil {
			return "", err
		}
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return "", err
	}
	c.fetched++
	// Numbered, because output names come from the pipeline.
	destination := filepath.Join(directory, fmt.Sprint(c.fetched))
	if err := c.fetch(ctx, workloadPath, destination); err != nil {
		return "", err
	}
	return destination, ownerReadable(destination)
}

// ownerReadable makes a copy readable: copies keep modes that may exclude the
// owner.
func ownerReadable(name string) error {
	return filepath.WalkDir(name, func(entry string, info fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		switch {
		case info.IsDir():
			// Before the walk reads the directory.
			return os.Chmod(entry, 0o700)
		case info.Type().IsRegular():
			return os.Chmod(entry, 0o600)
		}
		return nil
	})
}

// unreadable reports whether err means a file must be fetched from the
// workload. Workloads that run in place are this user's own.
func (c *collection) unreadable(err error) bool {
	return c.fetch != nil && !c.area.inPlace && errors.Is(err, fs.ErrPermission)
}

// read returns the content of a staged file the workload wrote.
func (c *collection) read(ctx context.Context, requestPath string) ([]byte, error) {
	content, err := c.area.readContained(c.identity, c.area.HostPath(c.identity, requestPath))
	if !c.unreadable(err) {
		return content, err
	}
	copied, fetchErr := c.copyOut(ctx, requestPath)
	if fetchErr != nil {
		return nil, fmt.Errorf("%w, and it could not be copied out of the workload's container either: %v", err, fetchErr)
	}
	return c.area.readContained(c.identity, copied)
}

// publishable returns where an artifact can be read: staged, or a copy if this
// process cannot read all of it. workloadPath is its path in the workload.
func (c *collection) publishable(ctx context.Context, staged, workloadPath string) (string, error) {
	err := c.area.contained(c.identity, staged)
	if err == nil && c.fetch != nil && !c.area.inPlace {
		err = readable(staged)
	}
	if !c.unreadable(err) {
		return staged, err
	}
	copied, fetchErr := c.copyOut(ctx, workloadPath)
	if fetchErr != nil {
		return "", fmt.Errorf("%w, and it could not be copied out of the workload's container either: %v", err, fetchErr)
	}
	// A link in the copy is followed on the host as one in staged is.
	return copied, c.area.contained(c.identity, copied)
}

// readable reports an error unless this process can read name and every file in
// it.
func readable(name string) error {
	root, err := filepath.EvalSymlinks(name)
	if err != nil {
		return err
	}
	return filepath.WalkDir(root, func(entry string, info fs.DirEntry, err error) error {
		if err != nil || !info.Type().IsRegular() {
			return err
		}
		file, err := os.Open(entry)
		if err != nil {
			return err
		}
		return file.Close()
	})
}

// customContent returns the host location of an artifact at a path its
// component chose.
func (c *collection) customContent(ctx context.Context, customPath string) (string, error) {
	a, identity := c.area, c.identity
	if !path.IsAbs(customPath) {
		return "", fmt.Errorf("its custom path %q is not absolute", customPath)
	}
	// The path is untrusted: ".." could escape the attempt's directory.
	customPath = path.Clean(customPath)
	if a.inPlace {
		// The process ran on this host and wrote the file where it said.
		return filepath.FromSlash(customPath), nil
	}
	if staged := a.HostPath(identity, customPath); pathExists(staged) {
		// Inside one of the directories the workload shares with the host.
		return staged, nil
	}
	if c.fetch == nil {
		return "", fmt.Errorf("its custom path %q is outside the directories this executor can read", customPath)
	}
	return c.copyOut(ctx, customPath)
}

// readContained reads a workload's file, refusing links that leave the
// attempt's directory. It opens without blocking and reads only regular files,
// because a named pipe would hang.
func (a *Area) readContained(identity runtime.TaskAttemptIdentity, name string) ([]byte, error) {
	if _, err := os.Lstat(name); err != nil {
		return nil, err
	}
	if err := a.contained(identity, name); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%q %w", filepath.Base(name), errNotRegular)
	}
	return io.ReadAll(file)
}

// errNotRegular reports a pipe, socket or device as output.
var errNotRegular = errors.New("is not a regular file")

// regularFilesOnly reports an error if name is or contains anything but regular
// files and directories, following links. A named pipe would hang the reader.
func regularFilesOnly(name string, checked map[string]bool) error {
	root, err := filepath.EvalSymlinks(name)
	if err != nil {
		return err
	}
	if checked[root] {
		// Links can form a cycle; each directory is checked once.
		return nil
	}
	checked[root] = true
	return filepath.WalkDir(root, func(entry string, info fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		target, err := os.Stat(entry)
		switch {
		case err != nil:
			return err
		case target.Mode().IsRegular():
			return nil
		case !target.IsDir():
			return fmt.Errorf("%q %w", filepath.Base(entry), errNotRegular)
		case info.Type()&fs.ModeSymlink != 0:
			// Walking does not enter the directory a link points to.
			return regularFilesOnly(entry, checked)
		default:
			return nil
		}
	})
}

// contained reports an error unless name and its contents stay inside the
// attempt's directory after following links.
//
// A container can leave a link to, say, /etc/passwd, which would publish the
// host's file. Workloads that run in place already have this process's access.
func (a *Area) contained(identity runtime.TaskAttemptIdentity, name string) error {
	if a.inPlace {
		return nil
	}
	boundary, err := filepath.EvalSymlinks(a.AttemptDirectory(identity))
	if err != nil {
		return err
	}
	return containedIn(boundary, name, map[string]bool{})
}

// containedIn checks name and everything reachable from it. filepath.Walk does
// not follow links, but the publisher does, so linked directories are checked
// too.
func containedIn(boundary, name string, checked map[string]bool) error {
	inside := func(entry string) (string, error) {
		resolved, err := filepath.EvalSymlinks(entry)
		if err != nil {
			return "", fmt.Errorf("%q cannot be resolved: %w", filepath.Base(entry), err)
		}
		if resolved != boundary && !strings.HasPrefix(resolved, boundary+string(filepath.Separator)) {
			return "", fmt.Errorf("%q is a link to %q, which is outside what the task may write", filepath.Base(entry), resolved)
		}
		return resolved, nil
	}
	root, err := inside(name)
	if err != nil {
		return err
	}
	if checked[root] {
		// Links can form a cycle; each directory is checked once.
		return nil
	}
	checked[root] = true
	return filepath.WalkDir(root, func(entry string, info fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if info.Type()&fs.ModeSymlink == 0 {
			return nil
		}
		resolved, err := inside(entry)
		if err != nil {
			return err
		}
		target, err := os.Stat(resolved)
		if err != nil {
			return err
		}
		if target.IsDir() {
			return containedIn(boundary, resolved, checked)
		}
		return nil
	})
}

func pathExists(name string) bool {
	_, err := os.Stat(name)
	return err == nil
}

// Collect reads a successful workload's outputs and publishes its artifacts. It
// can be repeated.
//
// fetch retrieves paths the host cannot see; nil if there are none.
func (a *Area) Collect(ctx context.Context, identity runtime.TaskAttemptIdentity, fetch Fetch) (runtime.TaskExecutionResult, error) {
	executorInput, parameterTypes, workspacePath, err := a.readRequest(identity)
	if err != nil {
		return failure(runtime.FatalInfrastructureFailure, "the staged request of attempt %q is unreadable, so its outputs cannot be collected: %v", identity.AttemptID, err)
	}
	view := requestView(executorInput)
	workload := a.workloadView(identity, executorInput, workspacePath)
	outputs := &collection{area: a, identity: identity, fetch: fetch}

	reported := &pipelinespec.ExecutorOutput{}
	if outputFile := view.GetOutputs().GetOutputFile(); outputFile != "" {
		content, err := outputs.read(ctx, outputFile)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			// Optional: components that report nothing do not write it.
		case errors.Is(err, errNotRegular):
			return failure(runtime.InvalidDeclaredOutput, "the executor output file cannot be read: %v", err)
		case outputs.unreadable(err):
			// The computation succeeded; see the artifacts below.
			return failure(runtime.FatalInfrastructureFailure, "the executor output file could not be read: %v", err)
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
		text, err := outputs.read(ctx, parameter.GetOutputFile())
		if outputs.unreadable(err) {
			// The component wrote it, and the computation succeeded.
			return failure(runtime.FatalInfrastructureFailure, "output parameter %q could not be read from %q: %v", name, parameter.GetOutputFile(), err)
		}
		if err != nil {
			return failure(runtime.InvalidDeclaredOutput, "the component did not write output parameter %q to %q: %v", name, parameter.GetOutputFile(), err)
		}
		value, err := component.TextToPbValue(string(text), parameterType)
		if err != nil {
			return failure(runtime.InvalidDeclaredOutput, "output parameter %q is not a valid %s: %v", name, parameterType, err)
		}
		result.OutputParameters[name] = value
	}

	if a.inPlace && workspacePath != "" {
		// Record workspace files by the mounted path, which every executor's
		// tasks use.
		for name, value := range result.OutputParameters {
			result.OutputParameters[name] = replaceInStrings(value, workspacePath, component.WorkspaceMountPath)
		}
	}

	// A component may return an input artifact. Record where it is stored, not
	// the path the component saw.
	storedInputs := map[string]string{}
	for name, list := range workload.GetInputs().GetArtifacts() {
		for index, seen := range list.GetArtifacts() {
			if stored := executorInput.GetInputs().GetArtifacts()[name].GetArtifacts()[index].GetUri(); seen.GetUri() != "" && stored != "" {
				storedInputs[seen.GetUri()] = stored
			}
		}
	}

	for name, list := range executorInput.GetOutputs().GetArtifacts() {
		published := &pipelinespec.ArtifactList{}
		for index, declared := range list.GetArtifacts() {
			artifact := proto.Clone(declared).(*pipelinespec.RuntimeArtifact)
			viewArtifact := view.GetOutputs().GetArtifacts()[name].GetArtifacts()[index]
			storedElsewhere := false
			customPath := ""
			if reportedList := reported.GetArtifacts()[name]; len(reportedList.GetArtifacts()) > index {
				update := proto.Clone(reportedList.GetArtifacts()[index]).(*pipelinespec.RuntimeArtifact)
				// The component may have chosen its own path.
				customPath = update.GetCustomPath()
				update.CustomPath = nil
				// Only a URI that differs from the workload's view was set by
				// the component.
				if update.GetUri() == workload.GetOutputs().GetArtifacts()[name].GetArtifacts()[index].GetUri() {
					update.Uri = ""
				}
				stored, isInput := storedInputs[update.GetUri()]
				if isInput {
					// This is an input's content, already stored.
					update.Uri, customPath = stored, ""
				}
				storedElsewhere = update.GetUri() != ""
				component.MergeRuntimeArtifacts(update, artifact)
				if storedElsewhere && !isInput {
					// Only the component knows of this location, so no preview
					// is published there.
					delete(artifact.GetMetadata().GetFields(), component.ArtifactPreviewMetadataKey)
				}
			}
			if !storedElsewhere && !metricsSchemaTitles[artifact.GetType().GetSchemaTitle()] {
				staged, writtenTo := a.HostPath(identity, artifactRequestPath(viewArtifact)), artifactRequestPath(viewArtifact)
				if customPath != "" {
					writtenTo = customPath
					if staged, err = outputs.customContent(ctx, customPath); err != nil {
						return failure(runtime.InvalidDeclaredOutput, "output artifact %q could not be read: %v", name, err)
					}
				}
				if _, err := os.Lstat(staged); err != nil {
					return failure(runtime.InvalidDeclaredOutput, "declared output artifact %q is missing at %q", name, writtenTo)
				}
				// The content may only be readable to the workload's user.
				staged, err = outputs.publishable(ctx, staged, path.Clean(writtenTo))
				if outputs.unreadable(err) {
					// As below: the computation succeeded.
					return failure(runtime.FatalInfrastructureFailure, "output artifact %q could not be read for publication: %v", name, err)
				}
				if err == nil {
					err = regularFilesOnly(staged, map[string]bool{})
				}
				if err != nil {
					return failure(runtime.InvalidDeclaredOutput, "output artifact %q cannot be published: %v", name, err)
				}
				if err := publish(ctx, staged, artifact.GetUri()); err != nil {
					// The computation succeeded, so never repeat it
					// automatically.
					return failure(runtime.FatalInfrastructureFailure, "failed to publish output artifact %q to %q after %d attempts: %v", name, artifact.GetUri(), publishAttempts, err)
				}
				if component.IsSiblingArtifactPreview(artifact.GetMetadata().GetFields()) {
					if err := outputs.publishPreview(ctx, writtenTo, customPath != "", artifact.GetUri()); err != nil {
						glog.Warningf("The optional preview of output artifact %q of attempt %s is not published; the artifact is unchanged: %v", name, identity.AttemptID, err)
						delete(artifact.GetMetadata().GetFields(), component.ArtifactPreviewMetadataKey)
					}
				}
			}
			published.Artifacts = append(published.Artifacts, artifact)
		}
		result.OutputArtifacts[name] = published
	}
	return result, nil
}

// publishPreview publishes the preview the SDK wrote beside an artifact, as the
// launcher does. artifactPath is the artifact's path in the workload; custom
// means the component chose it.
func (c *collection) publishPreview(ctx context.Context, artifactPath string, custom bool, uri string) error {
	previewPath := strings.TrimRight(artifactPath, "/") + component.ArtifactPreviewSiblingSuffix
	staged := c.area.HostPath(c.identity, previewPath)
	if custom {
		var err error
		if staged, err = c.customContent(ctx, previewPath); err != nil {
			return err
		}
	}
	// Not followed out of the attempt's directory, like the artifact.
	if err := c.area.contained(c.identity, staged); err != nil {
		return err
	}
	info, err := os.Stat(staged)
	switch {
	case err != nil:
		return err
	case !info.Mode().IsRegular():
		return fmt.Errorf("%q %w", filepath.Base(staged), errNotRegular)
	case info.Size() > component.ArtifactPreviewMaxBytes:
		return fmt.Errorf("%q is larger than %d bytes", filepath.Base(staged), component.ArtifactPreviewMaxBytes)
	}
	return publish(ctx, staged, strings.TrimRight(uri, "/")+component.ArtifactPreviewSiblingSuffix)
}

// publish uploads a staged artifact with a bounded number of attempts.
func publish(ctx context.Context, staged, uri string) error {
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
