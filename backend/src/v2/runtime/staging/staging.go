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

// Package staging keeps the files of task attempts on the host: the inputs
// an executor hands to a workload and the outputs it collects from it.
//
// Outputs are written to the attempt's own directory and published to their
// artifact URIs only after the workload succeeded, so a failed attempt
// publishes nothing.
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

// safeAttemptID restricts attempt IDs to what is valid both as a directory
// name and as part of a container name.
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
	// WorkspaceHostPath is the host directory of the run's workspace when
	// the attempt uses it.
	WorkspaceHostPath string `json:"workspaceHostPath,omitempty"`
}

// Area holds the files of task attempts under one host directory.
type Area struct {
	root    string
	inPlace bool
}

// New returns the area under root, an absolute host directory.
//
// With inPlace the workload is a host process that reads and writes the
// staged files where they are, so the executor input it is given names host
// paths. Otherwise the workload sees each staged directory at the path it has
// in the request, which the executor arranges, for example with bind mounts.
func New(root string, inPlace bool) (*Area, error) {
	if !filepath.IsAbs(root) {
		return nil, fmt.Errorf("staging root %q is not an absolute path; specify an absolute host directory", root)
	}
	return &Area{root: filepath.Clean(root), inPlace: inPlace}, nil
}

// Root returns the directory that holds every attempt's directory.
func (a *Area) Root() string { return a.root }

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

// Discard removes what was staged for an attempt. An attempt ID that Prepare
// refuses names no attempt's directory: joined to the root it can name the
// root itself or a directory beside it, so nothing is removed for it.
func (a *Area) Discard(identity runtime.TaskAttemptIdentity) error {
	if !safeAttemptID.MatchString(identity.AttemptID) {
		return nil
	}
	return os.RemoveAll(a.AttemptDirectory(identity))
}

// HostPath returns where a path of the request is staged on the host.
func (a *Area) HostPath(identity runtime.TaskAttemptIdentity, requestPath string) string {
	// Cleaned as an absolute path first, so that no ".." in it can lead out
	// of the attempt's directory, whoever chose the path.
	return filepath.Join(a.AttemptDirectory(identity), mirrorDirectory, filepath.FromSlash(path.Clean("/"+requestPath)))
}

// climbs reports whether a request path has a ".." segment. Such a path names
// one place to a workload, which resolves it, and another here, where it is
// kept inside the attempt's directory: it cannot be staged faithfully.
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
	// Command is the component's command and arguments with their
	// placeholders resolved for the workload.
	Command []string
	// Directories are the outermost staged directories. An executor whose
	// workload does not run in place must show each to the workload at its
	// RequestPath.
	Directories []Directory
}

func failed(condition runtime.FailureCondition, err error) error {
	return &runtime.ExecutionError{Condition: condition, Err: err}
}

// requestView returns the executor input with every artifact addressed by a
// path.
//
// A file:// artifact URI becomes its plain path: the KFP SDK derives an
// artifact's local path from its URI and only treats a URI without a scheme
// as already local. CustomPath carries the same path for this process's own
// placeholder resolution.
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

// workloadView returns the executor input as the attempt's workload must see
// it: the request's own paths, or for a workload that runs in place, where
// each of them is staged.
//
// workspace is the host directory of the run's workspace, or "". Parameters
// name the workspace by the path it is mounted at in a container; a process
// that runs in place is given the directory itself.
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

// replaceInStrings returns value with old replaced by new in every string it
// holds, at any depth.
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

// artifactRequestPath returns the path of an artifact's content in a request
// view, or "" when its URI has no local representation.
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

// Prepare stages the attempt's files and resolves its command. Its errors
// carry a terminal failure condition: nothing has been launched.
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
				// As in the launcher, an input stored elsewhere is passed by
				// URI only.
				continue
			}
			// Checked before anything is written: the URI is the
			// pipeline's to choose, and the download below is made by this
			// process, with its access to the host.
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
		// The run's workspace is not staged: every task works on the same
		// directory.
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

// directories creates the staged copy of each request directory and returns
// the outermost ones.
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
		// The component may run as any user, so the directory must be
		// writable regardless of this process's umask.
		if err := os.Chmod(host, 0o777); err != nil {
			return nil, failed(runtime.RetryableInfrastructureFailure, err)
		}
		// Sorted order puts a parent before its children, which it already
		// covers.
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

// Fetch copies a file or directory of a workload, at the path workloadPath
// has for the workload, to destination on the host, which does not exist. The
// copy belongs to this process's user, whoever the workload ran as.
//
// It is how this process gets at what it cannot read where the workload left
// it: a path outside the staged directories, or a file inside them that only
// the workload's user may read.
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

// copyOut fetches what the workload has at workloadPath and returns where the
// copy is.
func (c *collection) copyOut(ctx context.Context, workloadPath string) (string, error) {
	directory := filepath.Join(c.area.AttemptDirectory(c.identity), fetchedDirectory)
	if c.fetched == 0 {
		// Collection can be repeated: what an earlier pass fetched is not
		// what this one reads.
		if err := os.RemoveAll(directory); err != nil {
			return "", err
		}
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return "", err
	}
	c.fetched++
	// Numbered, not named after the output: an output's name is the
	// pipeline's to choose, and is not made part of a path here.
	destination := filepath.Join(directory, fmt.Sprint(c.fetched))
	if err := c.fetch(ctx, workloadPath, destination); err != nil {
		return "", err
	}
	return destination, ownerReadable(destination)
}

// ownerReadable lets this process read everything in a copy it owns. A copy
// keeps the modes its files have for the workload, which may deny them to
// their owner too.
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

// unreadable reports whether err says that this process may not read what a
// workload wrote, and the workload can be asked for a copy. A workload that
// runs in place is a process of this user: it has nothing this process cannot
// read, and no container to ask.
func (c *collection) unreadable(err error) bool {
	return c.fetch != nil && !c.area.inPlace && errors.Is(err, fs.ErrPermission)
}

// read returns the content of a file the workload wrote at requestPath, a
// path inside the staged directories.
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

// publishable returns where the content of an output artifact can be read for
// publication: staged, or a copy of it when this process may not read
// everything in staged. workloadPath is the path the content has for the
// workload.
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

// readable reports an error unless this process can read name and, when it is
// a directory, every file in it.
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

// customContent returns where on the host the content of an output artifact
// is, when its component chose the path it wrote it to.
func (c *collection) customContent(ctx context.Context, customPath string) (string, error) {
	a, identity := c.area, c.identity
	if !path.IsAbs(customPath) {
		return "", fmt.Errorf("its custom path %q is not absolute", customPath)
	}
	// The component reports the path, so it is not trusted: without this,
	// ".." segments would lead out of the attempt's directory on the host.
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

// readContained reads a file a workload wrote, refusing a link that leads out
// of the attempt's directory.
//
// A workload can also leave a named pipe there and end successfully. Opening
// one to read waits for a writer, so the file is opened without waiting, and
// only a regular file is read.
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

// errNotRegular reports an output that is neither a regular file nor a
// directory: a named pipe, a socket or a device.
var errNotRegular = errors.New("is not a regular file")

// regularFilesOnly reports an error unless name is a regular file or a
// directory that holds nothing else, following links as whoever publishes it
// will. Nothing else can be published, and a named pipe would keep whoever
// opens it waiting for a writer.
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

// contained reports an error unless name, and everything in it when it is a
// directory, is inside the attempt's directory once symbolic links are
// followed.
//
// A container shares directories with the host and can leave links in them.
// A link there is resolved on the host when the host reads it, so one that
// points at /etc/passwd would publish the host's file, not the container's.
// A workload that runs in place is a host process with the worker's own
// access to the host, and needs no such check.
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

// containedIn checks name and everything that reading it reaches, following
// every link as the reader will. Walking a directory does not enter the
// directories its links point to, and does not enter name itself when name
// is a link; whoever publishes the tree does. A link to a directory inside
// the boundary is therefore checked like that directory, wherever it is.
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

// Collect reads the outputs of a workload that ended successfully and
// publishes its artifacts. It can be repeated: reading and publication
// overwrite in place.
//
// fetch retrieves what a component wrote to a path of its own choosing that
// the host cannot see; nil when the workload has no such paths.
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
		// The process named workspace files by the host directory. They are
		// recorded by the mounted path, which is what every executor's tasks
		// are given.
		for name, value := range result.OutputParameters {
			result.OutputParameters[name] = replaceInStrings(value, workspacePath, component.WorkspaceMountPath)
		}
	}

	// A component may return an artifact it was given. It reports the
	// artifact as it saw it; what is recorded is where it is stored.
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
				// The component may have written the artifact to a path of
				// its own choosing instead of the one it was given.
				customPath = update.GetCustomPath()
				update.CustomPath = nil
				// The component saw the workload's view of the URI. Only a
				// different URI means it stored the artifact itself.
				if update.GetUri() == workload.GetOutputs().GetArtifacts()[name].GetArtifacts()[index].GetUri() {
					update.Uri = ""
				}
				if stored, isInput := storedInputs[update.GetUri()]; isInput {
					// Nothing is published: the content is the input's,
					// where the input is.
					update.Uri, customPath = stored, ""
				}
				storedElsewhere = update.GetUri() != ""
				component.MergeRuntimeArtifacts(update, artifact)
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
				// The workload may have run as a user this process is not,
				// and left content that only that user may read.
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
					// The computation succeeded; replaying it could repeat
					// its side effects, so this is never retried automatically.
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

// publishPreview publishes the preview the SDK wrote beside an output
// artifact, as the launcher does on a cluster: from the artifact's path with
// the preview's suffix to its URI with that suffix, so that the preview is
// not part of the artifact. artifactPath is the path the artifact has for
// the workload, which its component chose when custom is set.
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
