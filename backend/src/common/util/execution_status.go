// Copyright 2022 The Kubeflow Authors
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

package util

import (
	"github.com/kubeflow/pipelines/backend/src/common"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Data struct to represent Node status
type NodeStatus struct {
	ID          string
	DisplayName string
	// Type is the engine-specific node type (e.g. "Pod", "Retry", "DAG"). Used to identify
	// Retry group nodes so lifecycle propagation selects the current attempt.
	Type       string
	State      string
	StartTime  int64
	CreateTime int64
	FinishTime int64
	Children   []string
	// Message is the human-readable status message from the execution engine (e.g. "Back-off pulling image…"). May be empty.
	Message string
	// BoundaryID is the ID of the node whose template this node executes inside, as recorded by the
	// execution engine itself (Argo's NodeStatus.BoundaryID). Unlike Children, which can also carry
	// dependency-ordering edges between sibling tasks, BoundaryID always reflects the workflow's real
	// template nesting, so it is the field to use for containment checks. Empty for a node with no
	// enclosing template, such as the workflow's own root.
	BoundaryID string
	// TemplateName is the name of the template the node executes, as recorded by the execution
	// engine. The KFP compiler gives its generated boundaries recognizable template names (the
	// "entrypoint" DAG, "exit-hook-<dag>-<task>" hook DAGs), which structure alone cannot tell
	// from a real task's nodes. May be empty.
	TemplateName string
	// Hooked is true when the execution engine recorded the node as started by a lifecycle hook or
	// exit handler (Argo's NodeStatus.NodeFlag.Hooked). A name alone cannot say so: an ordinary
	// component can be named like the compiler's generated hook templates.
	Hooked bool
}

// Abstract interface to encapsulate the resources of the execution runtime specifically
// for status information. This interface is mainly to access the status related information
type ExecutionStatus interface {
	// FindObjectStoreArtifactKeyOrEmpty loops through all node running statuses and look up the first
	// S3 artifact with the specified nodeID and artifactName. Returns empty if nothing is found.
	FindObjectStoreArtifactKeyOrEmpty(nodeID string, artifactName string) string

	// Get information of current phase, high-level summary of where the Execution is in its lifecycle.
	Condition() common.ExecutionPhase

	// UNIX time the execution finished. If Execution is not finished, return 0
	FinishedAt() int64

	// FinishedAt in Time format
	FinishedAtTime() v1.Time

	// StartedAt in Time format
	StartedAtTime() v1.Time

	// IsInFinalState whether the workflow is in a final state.
	IsInFinalState() bool

	// details about the ExecutionSpec's current condition.
	Message() string

	// Any node status exists or not
	HasNodes() bool
	// Get node statuses, the NodeStatus data struct could be extended if needed
	NodeStatuses() map[string]NodeStatus
}
