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

// Package workspace provides pipeline run workspaces for executors that run
// on the worker's host.
package workspace

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"github.com/kubeflow/pipelines/backend/src/v2/runtime"
)

// HostDirectoryType is recorded on runs whose workspace is a host directory.
const HostDirectoryType = "host-directory"

// hostDirectoryVersion versions the data in this provisioner's references and
// attachments.
const hostDirectoryVersion = 1

// safeRunID restricts run IDs to what is valid as a directory name.
var safeRunID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// HostDirectory gives each run a directory of its own on the worker's host.
// Tasks share it for the duration of the run: a container has it mounted, a
// host process uses it where it is.
//
// The directory is not limited in size: the size a pipeline asks for, and its
// Kubernetes volume settings, mean nothing for a directory.
type HostDirectory struct {
	root string
	// emptier, when set, deletes what this process may not. See UseEmptier.
	emptier Emptier
}

// Emptier deletes everything inside a directory with more rights than this
// process has.
type Emptier func(ctx context.Context, directory string) error

// UseEmptier sets how a workspace is emptied when this process may not
// delete what is in it. Containers write to a workspace as their own user,
// usually root, and on a Linux host a worker that is not root cannot delete
// those files. The executor that ran the containers can, from a container.
func (p *HostDirectory) UseEmptier(emptier Emptier) {
	p.emptier = emptier
}

var _ runtime.WorkspaceProvisionerPlugin = (*HostDirectory)(nil)

// NewHostDirectory returns a provisioner that keeps workspaces under root, an
// absolute host directory.
func NewHostDirectory(root string) (*HostDirectory, error) {
	if !filepath.IsAbs(root) {
		return nil, fmt.Errorf("workspace root %q is not an absolute path; specify an absolute host directory", root)
	}
	return &HostDirectory{root: filepath.Clean(root)}, nil
}

func (p *HostDirectory) Type() string { return HostDirectoryType }

// location is what this provisioner stores in references and attachments.
type location struct {
	HostPath string `json:"hostPath"`
}

func (p *HostDirectory) directory(runID string) (string, error) {
	if !safeRunID.MatchString(runID) {
		return "", fmt.Errorf("run ID %q is not usable as a directory name; use letters, digits, '_', '.' and '-'", runID)
	}
	return filepath.Join(p.root, runID), nil
}

// Provision creates the run's directory, or returns the one it already has.
func (p *HostDirectory) Provision(_ context.Context, request runtime.WorkspaceRequest) (runtime.WorkspaceReference, error) {
	directory, err := p.directory(request.RunID)
	if err != nil {
		return runtime.WorkspaceReference{}, err
	}
	if err := os.MkdirAll(directory, 0o777); err != nil {
		return runtime.WorkspaceReference{}, fmt.Errorf("failed to create workspace directory %q; check its permissions: %w", directory, err)
	}
	// A container may run as any user, so the directory must be writable
	// regardless of this process's umask. Its parent is not, which keeps
	// other local users out.
	if err := os.Chmod(directory, 0o777); err != nil {
		return runtime.WorkspaceReference{}, err
	}
	if err := os.Chmod(p.root, 0o700); err != nil {
		return runtime.WorkspaceReference{}, err
	}
	data, err := json.Marshal(location{HostPath: directory})
	if err != nil {
		return runtime.WorkspaceReference{}, err
	}
	return runtime.WorkspaceReference{Provisioner: HostDirectoryType, Version: hostDirectoryVersion, Data: data}, nil
}

// owned returns the directory a reference names, after checking that this
// provisioner issued it and that it is one of its own workspaces.
func (p *HostDirectory) owned(reference runtime.WorkspaceReference) (string, error) {
	if reference.Provisioner != HostDirectoryType || reference.Version != hostDirectoryVersion {
		return "", fmt.Errorf("workspace reference %s/v%d was not issued by %s/v%d; route it to the provisioner that issued it", reference.Provisioner, reference.Version, HostDirectoryType, hostDirectoryVersion)
	}
	var stored location
	if err := json.Unmarshal(reference.Data, &stored); err != nil || stored.HostPath == "" {
		return "", fmt.Errorf("workspace reference names no directory: %v", err)
	}
	// Only a direct child of the root is ever created here; anything else is
	// not this provisioner's to hand out or delete.
	if filepath.Dir(filepath.Clean(stored.HostPath)) != p.root {
		return "", fmt.Errorf("workspace directory %q is not in the workspace root %q; the reference was issued with another configuration", stored.HostPath, p.root)
	}
	return filepath.Clean(stored.HostPath), nil
}

// ResolveAttachment returns how a workload on this host reaches the
// workspace, whichever executor runs it.
func (p *HostDirectory) ResolveAttachment(_ context.Context, reference runtime.WorkspaceReference, _ runtime.ExecutionTarget) (runtime.WorkspaceAttachment, error) {
	directory, err := p.owned(reference)
	if err != nil {
		return runtime.WorkspaceAttachment{}, err
	}
	data, err := json.Marshal(location{HostPath: directory})
	if err != nil {
		return runtime.WorkspaceAttachment{}, err
	}
	return runtime.WorkspaceAttachment{Provisioner: HostDirectoryType, Version: hostDirectoryVersion, Data: data}, nil
}

// Cleanup deletes the run's directory. Deleting one that is already gone is
// not an error.
func (p *HostDirectory) Cleanup(ctx context.Context, reference runtime.WorkspaceReference) error {
	directory, err := p.owned(reference)
	if err != nil {
		return err
	}
	err = os.RemoveAll(directory)
	if err != nil && p.emptier != nil {
		// What is left belongs to another user. The directory itself is
		// this process's own and goes once it is empty.
		if emptyErr := p.emptier(ctx, directory); emptyErr != nil {
			return fmt.Errorf("failed to delete workspace directory %q (%v), also with more rights; delete it manually: %w", directory, err, emptyErr)
		}
		err = os.RemoveAll(directory)
	}
	if err != nil {
		return fmt.Errorf("failed to delete workspace directory %q; delete it manually: %w", directory, err)
	}
	return nil
}

// HostPath returns the host directory of a workspace attached by the
// host-directory provisioner.
func HostPath(attachment *runtime.WorkspaceAttachment) (string, error) {
	if attachment.Provisioner != HostDirectoryType || attachment.Version != hostDirectoryVersion {
		return "", fmt.Errorf("workspace attachment %s/v%d is not a host directory, which is the only kind of workspace this executor can use", attachment.Provisioner, attachment.Version)
	}
	var attached location
	if err := json.Unmarshal(attachment.Data, &attached); err != nil || !filepath.IsAbs(attached.HostPath) {
		return "", fmt.Errorf("workspace attachment names no host directory: %v", err)
	}
	return attached.HostPath, nil
}
