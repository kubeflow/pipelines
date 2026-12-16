// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package mlmd

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	swfv1beta1 "github.com/kubeflow/pipelines/backend/src/crd/pkg/apis/scheduledworkflow/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
)

// CountActiveRuns reports run progress without listing Workflows or loading run IDs.
func (gate DrainGate) CountActiveRuns(ctx context.Context) (int64, error) {
	if gate.Database == nil {
		return 0, fmt.Errorf("active run count requires a database client")
	}
	if gate.SourceSingleUser {
		if err := gate.verifySingleUserSource(ctx); err != nil {
			return 0, err
		}
	}
	// Group byte-for-byte so a database collation cannot merge distinct states.
	// Use the drain gate's terminal states for both current and legacy rows.
	rows, err := gate.Database.QueryContext(ctx, `
		SELECT CAST(COALESCE(NULLIF(State, ''), Conditions) AS BINARY) AS run_state, COUNT(*)
		FROM run_details GROUP BY run_state`)
	if err != nil {
		return 0, fmt.Errorf("count active KFP runs: %w", err)
	}
	defer rows.Close()
	var activeRuns int64
	for rows.Next() {
		var state sql.NullString
		var count int64
		if err := rows.Scan(&state, &count); err != nil {
			return 0, err
		}
		if !slices.Contains(terminalDrainStates, strings.ToUpper(state.String)) {
			activeRuns += count
		}
	}
	return activeRuns, rows.Err()
}

const maxScheduleInventory = 4096

type scheduleState struct {
	UID             string `json:"uid"`
	Name            string `json:"name"`
	Namespace       string `json:"namespace"`
	JobEnabled      bool   `json:"jobEnabled"`
	WorkflowEnabled bool   `json:"workflowEnabled"`
}

type ScheduleInventory struct {
	Version int    `json:"version"`
	Status  string `json:"status"`
	Digest  string `json:"digest,omitempty"`
}

// InspectSchedules joins every recurring job in a dedicated KFP database to
// the corresponding ScheduledWorkflow in its dedicated scheduler namespace.
// Any extra resource or ambiguous identity prevents a matched inventory.
func InspectSchedules(ctx context.Context, db runInventoryReader, kube dynamic.Interface, namespace string) (ScheduleInventory, error) {
	if db == nil || kube == nil || namespace == "" {
		return ScheduleInventory{}, fmt.Errorf("schedule inventory requires database, Kubernetes client and namespace")
	}
	rows, err := db.QueryContext(ctx, "SELECT UUID, Name, Namespace, Enabled FROM jobs ORDER BY UUID LIMIT ?", maxScheduleInventory+1)
	if err != nil {
		return ScheduleInventory{}, fmt.Errorf("read recurring jobs: %w", err)
	}
	defer rows.Close()
	report := ScheduleInventory{Version: 1, Status: "matched"}
	mismatch := ScheduleInventory{Version: 1, Status: "identityMismatch"}
	schedules := []scheduleState{}
	pending := map[string]int{}
	for rows.Next() {
		var schedule scheduleState
		if err := rows.Scan(&schedule.UID, &schedule.Name, &schedule.Namespace, &schedule.JobEnabled); err != nil {
			return ScheduleInventory{}, err
		}
		if len(schedules) >= maxScheduleInventory {
			return ScheduleInventory{}, fmt.Errorf("schedule inventory exceeds %d jobs", maxScheduleInventory)
		}
		_, duplicate := pending[schedule.UID]
		if duplicate || schedule.UID == "" || schedule.Name == "" || schedule.Namespace != namespace {
			return mismatch, nil
		}
		pending[schedule.UID] = len(schedules)
		schedules = append(schedules, schedule)
	}
	if err := rows.Err(); err != nil {
		return ScheduleInventory{}, err
	}
	if err := rows.Close(); err != nil {
		return ScheduleInventory{}, err
	}

	resource := kube.Resource(swfv1beta1.SchemeGroupVersion.WithResource("scheduledworkflows")).Namespace(namespace)
	options := metav1.ListOptions{Limit: 200}
	for {
		page, err := resource.List(ctx, options)
		if err != nil {
			return ScheduleInventory{}, fmt.Errorf("list ScheduledWorkflows: %w", err)
		}
		for _, item := range page.Items {
			key := string(item.GetUID())
			index, ok := pending[key]
			if !ok || item.GetDeletionTimestamp() != nil ||
				schedules[index].Name != item.GetName() || item.GetNamespace() != namespace {
				return mismatch, nil
			}
			schedule := &schedules[index]
			// The v1beta1 API defines an omitted enabled value as false.
			enabled, _, err := unstructured.NestedBool(item.Object, "spec", "enabled")
			if err != nil {
				return ScheduleInventory{}, fmt.Errorf("read ScheduledWorkflow enabled state: %w", err)
			}
			schedule.WorkflowEnabled = enabled
			if schedule.JobEnabled != enabled {
				report.Status = "enabledMismatch"
			}
			delete(pending, key)
		}
		options.Continue = page.GetContinue()
		if options.Continue == "" {
			break
		}
	}
	if len(pending) != 0 {
		return mismatch, nil
	}
	if report.Status == "matched" {
		encoded, err := json.Marshal(schedules)
		if err != nil {
			return ScheduleInventory{}, err
		}
		report.Digest = fmt.Sprintf("%x", sha256.Sum256(encoded))
	}
	return report, nil
}
