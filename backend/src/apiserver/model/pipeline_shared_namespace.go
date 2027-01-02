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

package model

// PipelineSharedNamespace grants a consumer namespace read access (get, list and
// run creation) to a private pipeline. The pipeline's own Namespace remains its
// owner; consumers never gain write access through this row.
//
// The table deliberately has no foreign key to pipelines. On MySQL 8.0,
// creating a child table with a foreign key queues an exclusive metadata lock on
// the parent table behind in-flight transactions, stalling every pipeline read
// during an upgrade. Both deletion paths remove grants transactionally.
// Creation replaces any grants an older binary left behind for a reused ID.
type PipelineSharedNamespace struct {
	// PipelineID references the shared pipeline.
	PipelineID string `gorm:"column:PipelineId; not null; primaryKey; type:varchar(64)"`
	// Namespace is the consumer namespace. The index serves the
	// "pipelines shared with namespace X" lookup used by ListPipelines.
	Namespace string `gorm:"column:Namespace; not null; primaryKey; type:varchar(63); index:idx_pipeline_shared_namespaces_namespace"`
}

// TableName overrides GORM's table name inference.
func (PipelineSharedNamespace) TableName() string {
	return "pipeline_shared_namespaces"
}
