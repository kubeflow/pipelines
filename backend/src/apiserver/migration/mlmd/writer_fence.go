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
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// The database administrator publishes this view after verifying process
// shutdown. Its status column must reflect the live database access control.
type cutoverRecord struct {
	namespace, oldAPI, scheduler string
	oldAPIUID, schedulerUID      types.UID
}

func (gate DrainGate) readCutoverRecord(ctx context.Context) (cutoverRecord, error) {
	var record cutoverRecord
	rows, err := gate.Database.QueryContext(ctx, `SELECT Namespace, OldAPI, OldAPIUID, Scheduler, SchedulerUID, WritersFenced FROM mlmd_cutover_fence LIMIT 2`)
	if err != nil {
		return record, fmt.Errorf("read administrator's MLMD cutover record: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return record, err
		}
		return record, fmt.Errorf("MLMD cutover record is missing; confirm old writer shutdown and establish the database fence")
	}
	var fenced bool
	if err := rows.Scan(&record.namespace, &record.oldAPI, &record.oldAPIUID, &record.scheduler, &record.schedulerUID, &fenced); err != nil {
		return record, fmt.Errorf("read MLMD cutover record fields: %w", err)
	}
	if rows.Next() {
		return record, fmt.Errorf("MLMD cutover requires exactly one active cutover record for the destination database")
	}
	if err := rows.Err(); err != nil {
		return record, err
	}
	if record.namespace != gate.Namespace || record.oldAPI == "" || record.oldAPIUID == "" ||
		record.scheduler == "" || record.schedulerUID == "" || record.scheduler == record.oldAPI ||
		(gate.RecurringDeployment != "" && gate.RecurringDeployment != record.scheduler) ||
		(gate.PodName == "" && gate.Deployment != record.oldAPI) {
		return record, fmt.Errorf("MLMD cutover record does not match the configured writer Deployments")
	}
	if !fenced {
		return record, fmt.Errorf("legacy MySQL writer fence is inactive; prevent reconnection and close existing sessions")
	}
	return record, nil
}

func (gate DrainGate) checkSeparateOldAPI(ctx context.Context, record cutoverRecord) error {
	old, err := gate.Kubernetes.AppsV1().Deployments(gate.Namespace).Get(ctx, record.oldAPI, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("verify released API Deployment: %w", err)
	}
	if old.UID != record.oldAPIUID {
		return fmt.Errorf("released API Deployment was replaced; re-establish the MLMD writer fence")
	}
	if old.Spec.Replicas == nil || *old.Spec.Replicas != 0 || old.Status.ObservedGeneration < old.Generation {
		return fmt.Errorf("released API Deployment must stay scaled to zero during MLMD migration")
	}
	pods, err := deploymentPods(ctx, gate.Kubernetes, old)
	if err != nil {
		return err
	}
	if len(pods) != 0 {
		return fmt.Errorf("released API Deployment still has pods; wait before MLMD migration")
	}
	return nil
}
