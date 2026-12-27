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
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kubeflow/pipelines/backend/src/common/util"
	swf "github.com/kubeflow/pipelines/backend/src/crd/pkg/apis/scheduledworkflow"
	swfv1beta1 "github.com/kubeflow/pipelines/backend/src/crd/pkg/apis/scheduledworkflow/v1beta1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

var workflowResource = schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "workflows"}

func deploymentPods(ctx context.Context, kube kubernetes.Interface, deployment *appsv1.Deployment) ([]corev1.Pod, error) {
	selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
	if err != nil {
		return nil, fmt.Errorf("invalid selector for Deployment %s: %w", deployment.Name, err)
	}
	if deployment.Spec.Selector == nil || selector.Empty() {
		return nil, fmt.Errorf("missing selector for Deployment %s", deployment.Name)
	}
	pods, err := kube.CoreV1().Pods(deployment.Namespace).List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
	if err != nil {
		return nil, fmt.Errorf("list pods for Deployment %s: %w", deployment.Name, err)
	}
	return pods.Items, nil
}

// WaitForDeploymentPods waits for a scaled-down Deployment to observe the scale and lose its pods.
func WaitForDeploymentPods(ctx context.Context, kube kubernetes.Interface, namespace, name string) error {
	deployments := kube.AppsV1().Deployments(namespace)
	initial, err := deployments.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	err = wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		deployment, err := deployments.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		if deployment.UID != initial.UID || deployment.Spec.Replicas == nil || *deployment.Spec.Replicas != 0 {
			return false, fmt.Errorf("deployment %s was replaced or is not scaled to zero", name)
		}
		pods, err := deploymentPods(ctx, kube, deployment)
		return len(pods) == 0 && deployment.Status.ObservedGeneration >= deployment.Generation, err
	})
	if err != nil {
		return fmt.Errorf("wait for Deployment %s/%s pods to terminate: %w", namespace, name, err)
	}
	return nil
}

// DrainGate checks the maintenance cutover immediately before Phase 2/3.
// PodName is empty for the CLI and the current API pod name for startup.
type DrainGate struct {
	Database            runInventoryReader
	Kubernetes          kubernetes.Interface
	Workflows           dynamic.Interface
	Namespace           string
	Deployment          string
	PodName             string
	RecurringDeployment string
	SourceSingleUser    bool
	SourceDeployment    string // Released API Deployment, when startup requests historical fallback.
}

// Check refuses migration until the old writer is fenced and final reports
// have been stored. Listing failures are fatal: they cannot prove quiescence.
func (gate DrainGate) Check(ctx context.Context) error {
	if gate.Database == nil || gate.Kubernetes == nil || gate.Workflows == nil || gate.Namespace == "" || gate.Deployment == "" {
		return fmt.Errorf("MLMD drain gate requires database and Kubernetes clients, namespace, and deployment name")
	}
	if err := gate.CheckDrained(ctx); err != nil {
		return err
	}
	record, err := gate.readCutoverRecord(ctx)
	if err != nil {
		return err
	}
	recurring, err := gate.Kubernetes.AppsV1().Deployments(gate.Namespace).Get(ctx, record.scheduler, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("inspect recurring-run controller for MLMD maintenance: %w", err)
	}
	if recurring.UID != record.schedulerUID {
		return fmt.Errorf("recurring-run controller Deployment was replaced; re-establish the MLMD writer fence")
	}
	if recurring.Spec.Replicas == nil || *recurring.Spec.Replicas != 0 || recurring.Status.ObservedGeneration < recurring.Generation {
		return fmt.Errorf("recurring-run controller must be scaled to zero before MLMD migration")
	}
	recurringPods, err := deploymentPods(ctx, gate.Kubernetes, recurring)
	if err != nil {
		return fmt.Errorf("list recurring-run controller pods for MLMD maintenance: %w", err)
	}
	if len(recurringPods) != 0 {
		return fmt.Errorf("recurring-run controller pods are still running; wait before MLMD migration")
	}
	deployment, err := gate.Kubernetes.AppsV1().Deployments(gate.Namespace).Get(ctx, gate.Deployment, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("inspect API Deployment for MLMD writer fence: %w", err)
	}
	if deployment.Name == record.oldAPI {
		if deployment.UID != record.oldAPIUID {
			return fmt.Errorf("released API Deployment was replaced; re-establish the MLMD writer fence")
		}
	} else if err := gate.checkSeparateOldAPI(ctx, record); err != nil {
		return err
	}
	if deployment.Status.ObservedGeneration < deployment.Generation {
		return fmt.Errorf("API Deployment has not observed its writer-fence generation")
	}
	if deployment.Status.Replicas != deployment.Status.UpdatedReplicas {
		return fmt.Errorf("API Deployment rollout is incomplete; old replicas may restart")
	}
	pods, err := deploymentPods(ctx, gate.Kubernetes, deployment)
	if err != nil {
		return fmt.Errorf("list API pods for MLMD writer fence: %w", err)
	}
	if gate.PodName == "" {
		if deployment.Spec.Replicas == nil || *deployment.Spec.Replicas != 0 || len(pods) != 0 {
			return fmt.Errorf("old API Deployment must be scaled to zero with no remaining pods before CLI migration")
		}
		if _, annotated := deployment.Annotations[cutoverImageAnnotation]; annotated {
			if err := ValidateCutoverImage(deployment); err != nil {
				return err
			}
		}
	} else if err := checkStartupImages(deployment, pods, gate.PodName); err != nil {
		return err
	}
	return gate.CheckDrained(ctx)
}

// CheckDrained validates stored run and Workflow terminal reports before the
// old Deployment is scaled down. Check must still run after the writer fence.
func (gate DrainGate) CheckDrained(ctx context.Context) error {
	blockers, err := gate.Blockers(ctx)
	if err != nil {
		return err
	}
	if len(blockers) != 0 {
		return fmt.Errorf("%s", strings.Join(blockers, "; "))
	}
	return nil
}

// Blockers lists KFP runs and owned Workflows that are active or lack a final report.
func (gate DrainGate) Blockers(ctx context.Context) ([]string, error) {
	if gate.Database == nil || gate.Workflows == nil {
		return nil, fmt.Errorf("MLMD drain check requires database and Workflow clients")
	}
	if gate.SourceSingleUser {
		if err := gate.verifySingleUserSource(ctx); err != nil {
			return nil, err
		}
	}
	blockers, err := readRunBlockers(ctx, gate.Database)
	if err != nil {
		return nil, err
	}
	workflows := gate.Workflows.Resource(workflowResource).Namespace(metav1.NamespaceAll)
	// Page cluster-wide results because installations can own runs in multiple namespaces.
	const pageSize = 500
	options := metav1.ListOptions{LabelSelector: util.LabelKeyWorkflowRunId, Limit: pageSize}
	for {
		page, err := workflows.List(ctx, options)
		if err != nil {
			return nil, fmt.Errorf("list KFP Workflows for MLMD drain gate: %w", err)
		}
		for batch := range slices.Chunk(page.Items, pageSize) {
			found, err := gate.workflowBlockers(ctx, batch)
			if err != nil {
				return nil, err
			}
			blockers = append(blockers, found...)
		}
		options.Continue = page.GetContinue()
		if options.Continue == "" {
			break
		}
	}
	latestBlockers, err := readRunBlockers(ctx, gate.Database)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(blockers))
	for _, blocker := range blockers {
		seen[blocker] = true
	}
	for _, blocker := range latestBlockers {
		if !seen[blocker] {
			blockers = append(blockers, blocker)
		}
	}
	return blockers, nil
}

func (gate DrainGate) workflowBlockers(ctx context.Context, workflows []unstructured.Unstructured) ([]string, error) {
	runIDs := sets.New[string]()
	for i := range workflows {
		if id := workflows[i].GetLabels()[util.LabelKeyWorkflowRunId]; id != "" {
			runIDs.Insert(id)
		}
	}
	runs := map[string]runOwnership{}
	if len(runIDs) > 0 {
		var err error
		runs, err = readRunOwnership(ctx, gate.Database, gate.SourceSingleUser, sets.List(runIDs))
		if err != nil {
			return nil, err
		}
	}

	// Until the persistence agent reports a recurring Workflow, its job is
	// the only persisted installation identity.
	jobIDs := sets.New[string]()
	for i := range workflows {
		wf := &workflows[i]
		ref := scheduledWorkflowOwner(wf)
		owner := runs[wf.GetLabels()[util.LabelKeyWorkflowRunId]]
		if ref != nil && (owner.namespace != wf.GetNamespace() || owner.jobID != string(ref.UID)) {
			jobIDs.Insert(string(ref.UID))
		}
	}
	jobs, err := readRecurringJobs(ctx, gate.Database, sets.List(jobIDs))
	if err != nil {
		return nil, err
	}

	var blockers []string
	for i := range workflows {
		wf := &workflows[i]
		labels := wf.GetLabels()
		runID := labels[util.LabelKeyWorkflowRunId]
		owner, owned := runs[runID]
		namespace, name := wf.GetNamespace(), wf.GetName()
		if ref := scheduledWorkflowOwner(wf); ref != nil {
			job, found := jobs[string(ref.UID)]
			if found && job.name == ref.Name && job.namespace == namespace && (owner.namespace != namespace || owner.jobID != string(ref.UID)) {
				blockers = append(blockers, fmt.Sprintf("scheduled Workflow %s/%s lacks a stored terminal report for KFP run %q and recurring job %s", namespace, name, runID, ref.UID))
				continue
			}
		}
		if !owned || owner.namespace != namespace {
			if owned && owner.namespace == "" {
				blockers = append(blockers, fmt.Sprintf("KFP run %s lacks a namespace for Workflow ownership verification", runID))
			}
			continue
		}
		if owner.saved != nil {
			if owner.saved.Name != name {
				blockers = append(blockers, fmt.Sprintf("Workflow %s/%s conflicts with the persisted name for KFP run %s", namespace, name, runID))
				continue
			}
			if owner.saved.UID != "" && owner.saved.UID != wf.GetUID() {
				blockers = append(blockers, fmt.Sprintf("Workflow %s/%s conflicts with the persisted UID for KFP run %s", namespace, name, runID))
				continue
			}
		}
		phase, _, err := unstructured.NestedString(wf.Object, "status", "phase")
		switch {
		case err != nil || (phase != "Succeeded" && phase != "Failed" && phase != "Error"):
			blockers = append(blockers, fmt.Sprintf("Workflow %s/%s is not terminal", namespace, name))
		case labels[util.LabelKeyWorkflowPersistedFinalState] != "true":
			blockers = append(blockers, fmt.Sprintf("Workflow %s/%s has no stored terminal report", namespace, name))
		}
	}
	return blockers, nil
}

func scheduledWorkflowOwner(workflow *unstructured.Unstructured) *metav1.OwnerReference {
	ref := metav1.GetControllerOfNoCopy(workflow)
	if ref == nil || ref.APIVersion != swfv1beta1.SchemeGroupVersion.String() || ref.Kind != swf.Kind || ref.UID == "" {
		return nil
	}
	return ref
}

type runInventoryReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

var terminalDrainStates = []string{"SUCCEEDED", "FAILED", "SKIPPED", "CANCELED", "ERROR", "DONE", "DISABLED"}

func readRunBlockers(ctx context.Context, db runInventoryReader) ([]string, error) {
	const state = "COALESCE(NULLIF(State, ''), Conditions)"
	// Binary comparison keeps SQL collation from accepting an inexact
	// terminal state. Go evaluates any non-ASCII candidate as before.
	query := "SELECT UUID, " + state + ", FinishedAtInSec FROM run_details WHERE " +
		"FinishedAtInSec IS NULL OR FinishedAtInSec <= 0 OR " + state + " IS NULL OR " +
		"OCTET_LENGTH(" + state + ") <> CHAR_LENGTH(" + state + ") OR " +
		"CAST(UPPER(" + state + ") AS BINARY) NOT IN (" + drainPlaceholders(len(terminalDrainStates)) + ") ORDER BY UUID"
	args := make([]any, 0, len(terminalDrainStates))
	for _, state := range terminalDrainStates {
		args = append(args, state)
	}
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read KFP run blockers for MLMD drain gate: %w", err)
	}
	defer rows.Close()
	var blockers []string
	for rows.Next() {
		var id string
		var state sql.NullString
		var finished sql.NullInt64
		if err := rows.Scan(&id, &state, &finished); err != nil {
			return nil, err
		}
		switch {
		case !slices.Contains(terminalDrainStates, strings.ToUpper(state.String)):
			blockers = append(blockers, fmt.Sprintf("KFP run %s is not terminal (%q) and lacks a stored terminal report", id, state.String))
		case !finished.Valid || finished.Int64 <= 0:
			blockers = append(blockers, fmt.Sprintf("KFP run %s has no persisted finish time and lacks a stored terminal report", id))
		}
	}
	return blockers, rows.Err()
}

type recurringJob struct {
	name, namespace string
}

func readRecurringJobs(ctx context.Context, db runInventoryReader, ids []string) (map[string]recurringJob, error) {
	jobs := make(map[string]recurringJob, len(ids))
	if len(ids) == 0 {
		return jobs, nil
	}
	args := make([]any, 0, len(ids))
	for _, id := range ids {
		args = append(args, id)
	}
	query := "SELECT UUID, Name, Namespace FROM jobs WHERE UUID IN (" + drainPlaceholders(len(ids)) + ")"
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read recurring jobs for MLMD drain gate: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var job recurringJob
		if err := rows.Scan(&id, &job.name, &job.namespace); err != nil {
			return nil, err
		}
		jobs[id] = job
	}
	return jobs, rows.Err()
}

func loadRunNamespaces(ctx context.Context, db runInventoryReader, singleUser bool) (map[string]string, error) {
	runs, err := readRunOwnership(ctx, db, singleUser, nil)
	if err != nil {
		return nil, err
	}
	namespaces := make(map[string]string, len(runs))
	for id, owner := range runs {
		namespaces[id] = owner.namespace
	}
	return namespaces, nil
}

type runOwnership struct {
	namespace string
	jobID     string
	saved     *metav1.ObjectMeta
}

// A nil run ID list reads all ownership for migration planning. Drain checks
// pass only IDs from live Workflows.
func readRunOwnership(ctx context.Context, db runInventoryReader, singleUser bool, runIDs []string) (map[string]runOwnership, error) {
	const namespace = "COALESCE(NULLIF(NULLIF(r.Namespace, ''), '-'), NULLIF(e.Namespace, '-'), '')"
	query := "SELECT r.UUID, " + namespace + ", r.JobUUID, r.Name, CASE WHEN ? AND " + namespace + " = ''" +
		" THEN COALESCE(NULLIF(r.WorkflowRuntimeManifest, ''), r.PipelineRuntimeManifest) END" +
		" FROM run_details r LEFT JOIN experiments e ON e.UUID=r.ExperimentUUID"
	args := []any{singleUser}
	if len(runIDs) > 0 {
		query += " WHERE r.UUID IN (" + drainPlaceholders(len(runIDs)) + ")"
		for _, id := range runIDs {
			args = append(args, id)
		}
	}
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read KFP run ownership for MLMD migration: %w", err)
	}
	defer rows.Close()
	runs := make(map[string]runOwnership)
	for rows.Next() {
		var id, namespace string
		var jobID, name, manifest sql.NullString
		if err := rows.Scan(&id, &namespace, &jobID, &name, &manifest); err != nil {
			return nil, err
		}
		owner := runOwnership{namespace: namespace, jobID: jobID.String}
		if namespace == "" && manifest.String != "" {
			var saved struct {
				Metadata metav1.ObjectMeta `json:"metadata"`
			}
			if err := json.Unmarshal([]byte(manifest.String), &saved); err == nil && name.String != "" &&
				saved.Metadata.Name == name.String && saved.Metadata.Namespace != "" &&
				saved.Metadata.Labels[util.LabelKeyWorkflowRunId] == id {
				owner.namespace = saved.Metadata.Namespace
				owner.saved = &saved.Metadata
			}
		}
		runs[id] = owner
	}
	return runs, rows.Err()
}

func drainPlaceholders(count int) string {
	return strings.TrimSuffix(strings.Repeat("?,", count), ",")
}

// verifySingleUserSource checks the deployment's effective MULTIUSER setting
// for the explicit historical fallback. Unreadable sources fail closed.
func (gate DrainGate) verifySingleUserSource(ctx context.Context) error {
	if gate.Kubernetes == nil || gate.Namespace == "" || gate.Deployment == "" {
		return fmt.Errorf("single-user source verification requires the API Deployment settings")
	}
	source := gate.Deployment
	if gate.PodName != "" {
		source = gate.SourceDeployment
		if source == "" || source == gate.Deployment {
			return fmt.Errorf("historical single-user fallback at startup requires MLMD_MIGRATION_SOURCE_DEPLOYMENT to name the separate, retired source API Deployment")
		}
	}
	deployment, err := gate.Kubernetes.AppsV1().Deployments(gate.Namespace).Get(ctx, source, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("inspect source API Deployment for single-user fallback: %w", err)
	}
	if deployment.Status.ObservedGeneration < deployment.Generation || deployment.Status.Replicas != deployment.Status.UpdatedReplicas {
		return fmt.Errorf("source API Deployment %s rollout is incomplete; cannot verify its MULTIUSER setting", source)
	}
	if gate.PodName != "" {
		if deployment.Spec.Replicas == nil || *deployment.Spec.Replicas != 0 || deployment.Status.Replicas != 0 {
			return fmt.Errorf("source API Deployment %s must be scaled to zero before startup migration", source)
		}
		pods, err := deploymentPods(ctx, gate.Kubernetes, deployment)
		if err != nil {
			return fmt.Errorf("verify source API pods for single-user fallback: %w", err)
		}
		if len(pods) != 0 {
			return fmt.Errorf("source API Deployment %s still has pods; wait before startup migration", source)
		}
	}
	configMaps := gate.Kubernetes.CoreV1().ConfigMaps(gate.Namespace)
	for _, container := range deployment.Spec.Template.Spec.Containers {
		if container.Name != "ml-pipeline-api-server" {
			continue
		}
		const key = "MULTIUSER"
		var value string
		var explicit, stable bool
		for _, entry := range container.Env {
			if entry.Name != key {
				continue
			}
			if entry.ValueFrom == nil {
				value, explicit = entry.Value, true
				stable = true
				continue
			}
			ref := entry.ValueFrom.ConfigMapKeyRef
			if ref == nil {
				return fmt.Errorf("cannot verify API Deployment's MULTIUSER value source")
			}
			optional := ref.Optional != nil && *ref.Optional
			cm, err := configMaps.Get(ctx, ref.Name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) && optional {
				continue
			}
			if err != nil {
				return fmt.Errorf("read API MULTIUSER configuration: %w", err)
			}
			if setting, found := cm.Data[ref.Key]; found {
				value, explicit = setting, true
				stable = cm.Immutable != nil && *cm.Immutable
			} else if !optional {
				return fmt.Errorf("API MULTIUSER configuration key is missing")
			}
		}
		if !explicit {
			for _, source := range container.EnvFrom {
				if !strings.HasPrefix(key, source.Prefix) {
					continue
				}
				ref := source.ConfigMapRef
				if ref == nil {
					return fmt.Errorf("cannot verify API Deployment's MULTIUSER value from an envFrom secret")
				}
				cm, err := configMaps.Get(ctx, ref.Name, metav1.GetOptions{})
				if apierrors.IsNotFound(err) && ref.Optional != nil && *ref.Optional {
					continue
				}
				if err != nil {
					return fmt.Errorf("read API deployment configuration: %w", err)
				}
				if setting, ok := cm.Data[strings.TrimPrefix(key, source.Prefix)]; ok {
					value = setting
					stable = cm.Immutable != nil && *cm.Immutable
				}
			}
		}
		enabled, err := strconv.ParseBool(value)
		if err != nil || enabled {
			return fmt.Errorf("historical single-user fallback requires a single-user API Deployment with an explicit MULTIUSER=false environment setting")
		}
		// Existing containers retain the environment from their rollout.
		if !stable {
			return fmt.Errorf("historical single-user fallback requires literal MULTIUSER=false or an immutable source ConfigMap")
		}
		return nil
	}
	return fmt.Errorf("cannot verify source mode without the API server container")
}
