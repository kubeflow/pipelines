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

package mlmd_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"

	"github.com/kubeflow/pipelines/backend/src/apiserver/migration/mlmd"
	"github.com/kubeflow/pipelines/backend/src/apiserver/migration/mlmdfixture"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	pb "github.com/kubeflow/pipelines/third_party/ml-metadata/go/ml_metadata"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	kubetesting "k8s.io/client-go/testing"
)

var drainWorkflowListKinds = map[schema.GroupVersionResource]string{
	{Group: "argoproj.io", Version: "v1alpha1", Resource: "workflows"}: "WorkflowList",
}

func TestMySQLDrainWaitsForFirstRecurringReport(t *testing.T) {
	db, _, _, _ := scratchMySQLDatabase(t)
	mlmdfixture.RestoreReleasedKFPDatabase(t, db, string(releaseFixtureFile(t, "source.sql")))
	const jobID = "cfbc9eda-eca2-4782-95cc-a5836606b708"
	const runID = "da15639c-a730-4fc5-9d54-d77ccdb322c8"
	_, err := db.Exec(`INSERT INTO jobs (UUID, DisplayName, Name, Namespace, ServiceAccount,
		Description, MaxConcurrency, NoCatchup, CreatedAtInSec, Enabled, ExperimentUUID, PipelineId,
		PipelineName, Conditions) VALUES (?, 'scheduled', 'scheduled', 'kubeflow', '', '', 1, false, 0, false, '', '', '', '')`, jobID)
	require.NoError(t, err)
	for _, tc := range []struct {
		name, namespace, ownerUID, ownerName, phase, runID string
		wantBlocker                                        bool
	}{
		{"active without run row", "kubeflow", jobID, "scheduled", "Running", runID, true},
		{"terminal without run row", "kubeflow", jobID, "scheduled", "Succeeded", runID, true},
		{"terminal report for another job", "kubeflow", jobID, "scheduled", "Succeeded", "fbbb92af-be11-409e-9212-9dbd82e37f98", true},
		{"foreign namespace", "elsewhere", jobID, "scheduled", "Running", runID, false},
		{"foreign owner UID", "kubeflow", "other-job", "scheduled", "Running", runID, false},
		{"owner name differs", "kubeflow", jobID, "other-name", "Running", runID, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workflow := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "argoproj.io/v1alpha1", "kind": "Workflow", "status": map[string]any{"phase": tc.phase},
			}}
			workflow.SetName("scheduled-run")
			workflow.SetNamespace(tc.namespace)
			workflow.SetLabels(map[string]string{util.LabelKeyWorkflowRunId: tc.runID, util.LabelKeyWorkflowPersistedFinalState: "true"})
			workflow.SetOwnerReferences([]metav1.OwnerReference{{
				APIVersion: "kubeflow.org/v1beta1", Kind: "ScheduledWorkflow", Name: tc.ownerName, UID: types.UID(tc.ownerUID), Controller: proto.Bool(true),
			}})
			recorded := &recordedDrainQueries{DB: db}
			gate := mlmd.DrainGate{Database: recorded, Workflows: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), drainWorkflowListKinds, workflow)}
			blockers, err := gate.Blockers(context.Background())
			require.NoError(t, err)
			if tc.wantBlocker {
				require.Len(t, blockers, 1)
				require.Contains(t, blockers[0], "kubeflow/scheduled-run")
				require.Contains(t, blockers[0], tc.runID)
				require.Contains(t, blockers[0], "lacks a stored terminal report")
			} else {
				require.Empty(t, blockers)
			}
			require.Len(t, recorded.queries, 4)
			require.Contains(t, recorded.queries[1], "WHERE r.UUID IN (?)")
			require.Contains(t, recorded.queries[2], "FROM jobs WHERE UUID IN (?)")
		})
	}
}

func TestMySQLDrainRequiresAffirmativeSingleUserSource(t *testing.T) {
	db, _, _, _ := releasedDatabase(t)
	const namespace = "kubeflow"
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "ml-pipeline", Namespace: namespace},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "ml-pipeline-api-server", Args: []string{"--config=/config"}, VolumeMounts: []corev1.VolumeMount{{Name: "config", MountPath: "/config"}}}},
			Volumes:    []corev1.Volume{{Name: "config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "api-config"}}}}},
		}}},
	}
	kube := kubefake.NewClientset(deployment, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "api-config", Namespace: namespace},
		Data:       map[string]string{"config.json": `{"MULTIUSER":true}`, "MULTIUSER": "false"},
	})
	gate := mlmd.DrainGate{
		Database: db, Kubernetes: kube, Workflows: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), drainWorkflowListKinds),
		Namespace: namespace, Deployment: deployment.Name, SourceSingleUser: true,
	}
	ctx := context.Background()
	_, err := gate.Blockers(ctx)
	require.ErrorContains(t, err, "MULTIUSER=false")
	deployment.Spec.Template.Spec.Containers[0].EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
		LocalObjectReference: corev1.LocalObjectReference{Name: "api-config"},
	}}}
	_, err = kube.AppsV1().Deployments(namespace).Update(ctx, deployment, metav1.UpdateOptions{})
	require.NoError(t, err)
	_, err = gate.Blockers(ctx)
	require.ErrorContains(t, err, "immutable source ConfigMap")
	deployment.Spec.Template.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "MULTIUSER", Value: "false"}}
	_, err = kube.AppsV1().Deployments(namespace).Update(ctx, deployment, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, gate.CheckDrained(ctx))

	gate.PodName = "target-api"
	_, err = gate.Blockers(ctx)
	require.ErrorContains(t, err, "MLMD_MIGRATION_SOURCE_DEPLOYMENT")
	gate.SourceDeployment = deployment.Name
	_, err = gate.Blockers(ctx)
	require.ErrorContains(t, err, "separate, retired source API Deployment")
	source := deployment.DeepCopy()
	source.Name = "source-api"
	source.Spec.Replicas = proto.Int32(0)
	source.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": "source-api"}}
	source.Spec.Template.Labels = source.Spec.Selector.MatchLabels
	source.Spec.Template.Spec.Containers[0].Env[0].Value = "true"
	_, err = kube.AppsV1().Deployments(namespace).Create(ctx, source, metav1.CreateOptions{})
	require.NoError(t, err)
	gate.SourceDeployment = source.Name
	_, err = gate.Blockers(ctx)
	require.ErrorContains(t, err, "MULTIUSER=false")
	source.Spec.Template.Spec.Containers[0].Env[0].Value = "false"
	_, err = kube.AppsV1().Deployments(namespace).Update(ctx, source, metav1.UpdateOptions{})
	require.NoError(t, err)
	_, err = kube.CoreV1().Pods(namespace).Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "source-pod", Namespace: namespace, Labels: source.Spec.Template.Labels},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = gate.Blockers(ctx)
	require.ErrorContains(t, err, "still has pods")
	require.NoError(t, kube.CoreV1().Pods(namespace).Delete(ctx, "source-pod", metav1.DeleteOptions{}))
	require.NoError(t, gate.CheckDrained(ctx))
}

type recordedDrainQueries struct {
	*sql.DB
	queries []string
}

func (db *recordedDrainQueries) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	db.queries = append(db.queries, query)
	return db.DB.QueryContext(ctx, query, args...)
}

func TestMySQLDrainQueriesOnlyBlockersWithoutLiveWorkflows(t *testing.T) {
	db, _, _, _ := releasedDatabase(t)
	recorded := &recordedDrainQueries{DB: db}
	workflows := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), drainWorkflowListKinds)
	workflows.PrependReactor("list", "workflows", func(kubetesting.Action) (bool, runtime.Object, error) {
		_, err := db.Exec("UPDATE run_details SET State='Running'")
		return false, nil, err
	})
	gate := mlmd.DrainGate{Database: recorded, Workflows: workflows}
	blockers, err := gate.Blockers(context.Background())
	require.NoError(t, err)
	require.NotEmpty(t, blockers, "the final SQL check must detect a run that becomes active during the list")
	require.Contains(t, blockers[0], "is not terminal")
	require.Len(t, recorded.queries, 2)
	for _, query := range recorded.queries {
		require.Contains(t, query, "WHERE")
		require.NotContains(t, query, "JOIN")
		require.NotContains(t, query, "Manifest")
	}
}

func TestMySQLDrainPreservesLegacyStateAndFinishTimeChecks(t *testing.T) {
	db, _, _, _ := releasedDatabase(t)
	gate := mlmd.DrainGate{Database: db, Workflows: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), drainWorkflowListKinds)}
	for _, tc := range []struct {
		name       string
		state      *string
		conditions string
		finished   *int64
		want       string
	}{
		{"null state uses conditions", nil, "sUcCeEdEd", proto.Int64(1), ""},
		{"empty state uses conditions", proto.String(""), "FAILED", proto.Int64(1), ""},
		{"state takes precedence", proto.String("Running"), "Succeeded", proto.Int64(1), "is not terminal"},
		{"accented state is unrecognized", proto.String("cancéled"), "Succeeded", proto.Int64(1), "is not terminal"},
		{"terminal without finish", proto.String("Done"), "", nil, "has no persisted finish time"},
		{"terminal with zero finish", proto.String("Disabled"), "", proto.Int64(0), "has no persisted finish time"},
		{"terminal with negative finish", proto.String("Skipped"), "", proto.Int64(-1), "has no persisted finish time"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := db.Exec("UPDATE run_details SET State=?, Conditions=?, FinishedAtInSec=?", tc.state, tc.conditions, tc.finished)
			require.NoError(t, err)
			err = gate.CheckDrained(context.Background())
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
			}
		})
	}
}

func TestMySQLDrainUsesVerifiedHistoricalWorkflowNamespace(t *testing.T) {
	db, _, _, _ := releasedDatabase(t)
	runID := releasedRunID(t, readMigrationFixture(t), "success-first")
	const workflowNS = "migration-fixture"
	labels := map[string]string{util.LabelKeyWorkflowRunId: runID, util.LabelKeyWorkflowPersistedFinalState: "true"}
	manifest, err := json.Marshal(map[string]any{"metadata": metav1.ObjectMeta{
		Name: "original", Namespace: workflowNS, UID: "original-uid", Labels: labels,
	}})
	require.NoError(t, err)
	_, err = db.Exec("UPDATE run_details SET Name='original', Namespace='-', State='SUCCEEDED', FinishedAtInSec=1700000003, WorkflowRuntimeManifest=? WHERE UUID=?", string(manifest), runID)
	require.NoError(t, err)
	_, err = db.Exec("UPDATE experiments SET Namespace='-'")
	require.NoError(t, err)

	const deploymentNS = "kubeflow"
	kube := kubefake.NewClientset(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "ml-pipeline", Namespace: deploymentNS},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "ml-pipeline-api-server", EnvFrom: []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: "api-mode"},
			}}},
		}}}}},
	}, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "api-mode", Namespace: deploymentNS},
		Immutable: proto.Bool(true), Data: map[string]string{"MULTIUSER": "false"}})
	workflow := func(namespace, uid, phase string, persisted bool) *unstructured.Unstructured {
		wf := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "argoproj.io/v1alpha1", "kind": "Workflow", "status": map[string]any{"phase": phase},
		}}
		wf.SetName("original")
		wf.SetNamespace(namespace)
		wf.SetUID(types.UID(uid))
		wf.SetLabels(map[string]string{util.LabelKeyWorkflowRunId: runID})
		if persisted {
			wf.SetLabels(labels)
		}
		return wf
	}
	gvr := schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "workflows"}
	ctx := context.Background()
	for _, tc := range []struct {
		name       string
		singleUser bool
		workflows  []runtime.Object
		want       string
	}{
		{name: "historical", singleUser: true, workflows: []runtime.Object{workflow(workflowNS, "original-uid", "Succeeded", true)}},
		{name: "strict", workflows: []runtime.Object{workflow(workflowNS, "original-uid", "Succeeded", true)}, want: "lacks a namespace"},
		{name: "active", singleUser: true, workflows: []runtime.Object{workflow(workflowNS, "original-uid", "Running", true)}, want: "is not terminal"},
		{name: "unreported", singleUser: true, workflows: []runtime.Object{workflow(workflowNS, "original-uid", "Succeeded", false)}, want: "no stored terminal report"},
		{name: "foreign namespace", singleUser: true, workflows: []runtime.Object{workflow("other", "other-uid", "Running", false)}},
		{name: "replacement UID", singleUser: true, workflows: []runtime.Object{workflow(workflowNS, "other-uid", "Succeeded", true)}, want: "conflicts with the persisted UID"},
		{name: "deleted", singleUser: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dynamic := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{gvr: "WorkflowList"}, tc.workflows...)
			gate := mlmd.DrainGate{Database: db, Kubernetes: kube, Workflows: dynamic, Namespace: deploymentNS, Deployment: "ml-pipeline", SourceSingleUser: tc.singleUser}
			err := gate.CheckDrained(ctx)
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
			} else {
				require.NoError(t, err)
			}
		})
	}
	deployment, err := kube.AppsV1().Deployments(deploymentNS).Get(ctx, "ml-pipeline", metav1.GetOptions{})
	require.NoError(t, err)
	deployment.Spec.Template.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "MULTIUSER", Value: "true"}}
	_, err = kube.AppsV1().Deployments(deploymentNS).Update(ctx, deployment, metav1.UpdateOptions{})
	require.NoError(t, err)
	gate := mlmd.DrainGate{Database: db, Kubernetes: kube, Workflows: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()),
		Namespace: deploymentNS, Deployment: "ml-pipeline", SourceSingleUser: true}
	_, err = gate.Blockers(ctx)
	require.ErrorContains(t, err, "requires a single-user API Deployment")
}

type namespaceFixtureSource struct{ fixtureClient }

func (namespaceFixtureSource) GetExecutionTypes(context.Context, *pb.GetExecutionTypesRequest, ...grpc.CallOption) (*pb.GetExecutionTypesResponse, error) {
	return &pb.GetExecutionTypesResponse{}, nil
}

func TestMySQLMigrationChecksNamespaceAfterEligibility(t *testing.T) {
	runID := releasedRunID(t, readMigrationFixture(t), "success-first")
	const workflowNamespace = "migration-fixture"
	const deploymentNamespace = "kubeflow"
	for _, tc := range []struct {
		name, executionType   string
		singleUser, wantError bool
	}{
		{name: "unsupported execution skips", executionType: "custom.Unsupported"},
		{name: "supported execution needs a verified namespace", executionType: "system.ContainerExecution", wantError: true},
		{name: "supported execution adopts the saved Workflow namespace", executionType: "system.ContainerExecution", singleUser: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db, _, _, _ := releasedDatabase(t)
			installDrainFixtureFence(t, db)
			// This source contains only an execution and artifact, with no legacy cache references.
			_, err := db.Exec("DELETE FROM tasks")
			require.NoError(t, err)
			manifest, err := json.Marshal(map[string]any{"metadata": metav1.ObjectMeta{
				Name: "original", Namespace: workflowNamespace, UID: "original-uid",
				Labels: map[string]string{util.LabelKeyWorkflowRunId: runID},
			}})
			require.NoError(t, err)
			_, err = db.Exec("UPDATE run_details SET Namespace='-', Name='original', WorkflowRuntimeManifest=? WHERE UUID=?", string(manifest), runID)
			require.NoError(t, err)
			_, err = db.Exec("UPDATE experiments SET Namespace='-'")
			require.NoError(t, err)
			deployment := func(name string) *appsv1.Deployment {
				return &appsv1.Deployment{
					ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: deploymentNamespace, UID: types.UID(name), Generation: 1},
					Spec: appsv1.DeploymentSpec{
						Replicas: proto.Int32(0),
						Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
						Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "ml-pipeline-api-server", Env: []corev1.EnvVar{{Name: "MULTIUSER", Value: "false"}}}},
						}},
					},
					Status: appsv1.DeploymentStatus{ObservedGeneration: 1},
				}
			}
			gvr := schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "workflows"}
			gate := mlmd.DrainGate{
				Database: db, Namespace: deploymentNamespace, Deployment: "ml-pipeline", SourceSingleUser: tc.singleUser,
				Kubernetes: kubefake.NewClientset(deployment("ml-pipeline"), deployment("ml-pipeline-scheduledworkflow")),
				Workflows:  dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{gvr: "WorkflowList"}),
			}
			source := namespaceFixtureSource{fixtureClient{
				executions: &pb.GetExecutionsResponse{Executions: []*pb.Execution{{
					Id: proto.Int64(1), Type: proto.String(tc.executionType),
				}}},
				contexts: map[int64]*pb.GetContextsByExecutionResponse{1: {
					Contexts: []*pb.Context{{Type: proto.String("system.PipelineRun"), Name: proto.String(runID)}},
				}},
				artifacts: &pb.GetArtifactsResponse{Artifacts: []*pb.Artifact{{Id: proto.Int64(7), Type: proto.String("system.Dataset")}}},
				events: &pb.GetEventsByExecutionIDsResponse{Events: []*pb.Event{{
					ExecutionId: proto.Int64(1), ArtifactId: proto.Int64(7), Type: pb.Event_OUTPUT.Enum(),
					Path: &pb.Event_Path{Steps: []*pb.Event_Path_Step{{Value: &pb.Event_Path_Step_Key{Key: "dataset"}}}},
				}}},
			}}
			require.NoError(t, mlmd.ValidateSource(ctx, db, source))
			require.NoError(t, gate.Check(ctx))
			report, err := mlmd.MigrateFenced(ctx, source, db, fixtureMigrationOptions, gate)
			if tc.wantError {
				require.ErrorContains(t, err, "cannot verify the persisted namespace")
				var writes int
				require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=DATABASE()
					AND table_name IN ('tasks_pre_migration','tasks_migration_tmp','mlmd_migration_state','artifacts','artifact_tasks')`).Scan(&writes))
				require.Zero(t, writes)
				return
			}
			require.NoError(t, err)
			if !tc.singleUser {
				require.Zero(t, report.Tasks)
				require.Equal(t, 1, report.SkippedByKind["execution"])
				require.Contains(t, report.Skipped, mlmd.Skip{
					Kind: "execution", ID: 1, Reason: `execution 1 has unsupported type "custom.Unsupported"`,
				})
				return
			}
			require.Equal(t, 1, report.Tasks)
			require.Equal(t, 1, report.Links)
			var taskNamespace, artifactNamespace string
			require.NoError(t, db.QueryRow("SELECT t.Namespace,a.Namespace FROM artifact_tasks l JOIN tasks t ON t.UUID=l.TaskID JOIN artifacts a ON a.UUID=l.ArtifactID WHERE l.TaskID=? AND l.ArtifactKey='dataset'", mlmd.ExecutionUUID(1)).Scan(&taskNamespace, &artifactNamespace))
			require.Equal(t, workflowNamespace, taskNamespace)
			require.Empty(t, artifactNamespace, "single-user artifacts keep the parent branch’s global namespace")
		})
	}
}
