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
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kubeflow/pipelines/backend/src/apiserver/migration/mlmd"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	kubetesting "k8s.io/client-go/testing"
)

func fencedDeployment(namespace, name string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, UID: types.UID(name), Generation: 1},
		Spec: appsv1.DeploymentSpec{Replicas: proto.Int32(0), Selector: &metav1.LabelSelector{
			MatchLabels: map[string]string{"app": name},
		}},
		Status: appsv1.DeploymentStatus{ObservedGeneration: 1},
	}
}

func installDrainFixtureFence(t *testing.T, db *sql.DB) {
	t.Helper()
	_, err := db.Exec(`CREATE VIEW mlmd_cutover_fence AS SELECT
		'kubeflow' AS Namespace, 'ml-pipeline' AS OldAPI, 'ml-pipeline' AS OldAPIUID,
		'ml-pipeline-scheduledworkflow' AS Scheduler, 'ml-pipeline-scheduledworkflow' AS SchedulerUID,
		1 AS WritersFenced`)
	require.NoError(t, err)
}

func publishTestFence(t *testing.T, db *sql.DB, namespace, writer string) {
	t.Helper()
	installer, err := os.ReadFile("writer-fence.sql")
	require.NoError(t, err)
	_, err = db.Exec(fmt.Sprintf(`SET @writer_fence_preflight=0, @namespace='%s', @old_api='old-api', @old_api_uid='old-api',
		@scheduler='renamed-scheduler', @scheduler_uid='renamed-scheduler',
		@legacy_writer='%s'; %s`, namespace, writer, installer))
	require.NoError(t, err)
}

func preflightTestFence(t *testing.T, db *sql.DB, writer string) (bool, error) {
	t.Helper()
	installer, err := os.ReadFile("writer-fence.sql")
	require.NoError(t, err)
	var ready bool
	err = db.QueryRow(fmt.Sprintf("SET @writer_fence_preflight=1, @legacy_writer='%s'; %s", writer, installer)).Scan(&ready)
	return ready, err
}

func TestMariaDBWriterFenceOperatorProcedure(t *testing.T) {
	ctx := t.Context()
	db, _, config, schema := scratchMigrationDatabase(t, mariaDBTestDSN)
	const namespace = "kubeflow"
	user := "legacy_" + schema[len(schema)-16:]
	account := "'" + user + "'@'%'"
	otherHost := "'" + user + "'@'localhost'"
	definerName := "fence_" + schema[len(schema)-16:]
	definerAccount := "'" + definerName + "'@'%'"
	candidateName := "candidate_" + schema[len(schema)-16:]
	candidateAccount := "'" + candidateName + "'@'%'"
	accounts := strings.Join([]string{account, otherHost, definerAccount, candidateAccount}, ", ")
	_, err := db.Exec("CREATE USER " + accounts)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := db.Exec("DROP USER " + accounts)
		require.NoError(t, err)
	})
	_, err = db.Exec("GRANT SELECT ON `" + schema + "`.* TO " + account)
	require.NoError(t, err)
	config.User, config.Passwd = user, ""
	writer, err := sql.Open("mysql", config.FormatDSN())
	require.NoError(t, err)
	defer writer.Close()
	writer.SetMaxIdleConns(0)
	legacy, err := writer.Conn(ctx)
	require.NoError(t, err)
	defer legacy.Close()

	config.User = definerName
	definer, err := sql.Open("mysql", config.FormatDSN())
	require.NoError(t, err)
	defer definer.Close()
	_, err = db.Exec("GRANT CREATE VIEW, DROP ON `" + schema + "`.* TO " + definerAccount)
	require.NoError(t, err)
	_, err = db.Exec("GRANT SELECT ON mysql.user TO " + definerAccount)
	require.NoError(t, err)
	_, err = preflightTestFence(t, definer, user)
	require.ErrorContains(t, err, "global_priv")
	_, err = db.Exec("GRANT SELECT ON mysql.global_priv TO " + definerAccount)
	require.NoError(t, err)
	ready, err := preflightTestFence(t, definer, user)
	require.NoError(t, err)
	require.False(t, ready, "preflight requires visibility into other sessions")
	_, err = db.Exec("GRANT PROCESS ON *.* TO " + definerAccount)
	require.NoError(t, err)
	// Global privilege changes take effect on new connections.
	definer.SetMaxIdleConns(0)
	ready, err = preflightTestFence(t, definer, user)
	require.NoError(t, err)
	require.True(t, ready, "preflight must pass while the legacy session is still active")
	var views int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM information_schema.VIEWS WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='mlmd_cutover_fence'").Scan(&views))
	require.Zero(t, views, "preflight must leave the schema unchanged")

	restorePinnedReleaseDatabaseForMariaDB(t, db)
	publishTestFence(t, definer, namespace, user)
	_, err = db.Exec("GRANT SELECT ON `" + schema + "`.* TO " + candidateAccount)
	require.NoError(t, err)
	config.User = candidateName
	candidate, err := sql.Open("mysql", config.FormatDSN())
	require.NoError(t, err)
	defer candidate.Close()
	oldAPI := fencedDeployment(namespace, "old-api")
	gate := mlmd.DrainGate{
		Database: candidate, Kubernetes: kubefake.NewClientset(oldAPI, fencedDeployment(namespace, "renamed-scheduler")),
		Workflows: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), drainWorkflowListKinds),
		Namespace: namespace, Deployment: oldAPI.Name,
	}
	_, err = db.Exec("ALTER USER " + account + " ACCOUNT LOCK")
	require.NoError(t, err)
	require.ErrorContains(t, writer.PingContext(ctx), "locked")
	_, err = db.Exec("ALTER USER " + otherHost + " ACCOUNT LOCK")
	require.NoError(t, err)
	require.ErrorContains(t, gate.Check(ctx), "fence is inactive")
	require.NoError(t, legacy.Close())
	require.Eventually(t, func() bool { return gate.Check(ctx) == nil }, 2*time.Second, 10*time.Millisecond)
	_, err = db.Exec("REVOKE PROCESS ON *.* FROM " + definerAccount)
	require.NoError(t, err)
	require.ErrorContains(t, gate.Check(ctx), "fence is inactive")
	_, err = db.Exec("GRANT PROCESS ON *.* TO " + definerAccount)
	require.NoError(t, err)
	require.NoError(t, gate.Check(ctx))
	_, err = db.Exec("ALTER USER " + otherHost + " ACCOUNT UNLOCK")
	require.NoError(t, err)
	require.ErrorContains(t, gate.Check(ctx), "fence is inactive")
}

func TestMySQLWriterFenceBlocksReconnectAndChecksExistingSession(t *testing.T) {
	ctx := context.Background()
	db, _, config, schema := releasedDatabase(t)
	const namespace = "kubeflow"
	oldAPI := fencedDeployment(namespace, "old-api")
	scheduler := fencedDeployment(namespace, "renamed-scheduler")
	kube := kubefake.NewClientset(oldAPI, scheduler)
	gate := mlmd.DrainGate{
		Database: db, Kubernetes: kube, Workflows: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), drainWorkflowListKinds),
		Namespace: namespace, Deployment: oldAPI.Name,
	}
	require.ErrorContains(t, gate.Check(ctx), "cutover record")
	user := "legacy_" + schema[len(schema)-16:]
	account := "'" + user + "'@'%'"
	_, err := db.Exec("CREATE USER " + account)
	require.NoError(t, err)
	t.Cleanup(func() { _, err := db.Exec("DROP USER " + account); require.NoError(t, err) })
	_, err = db.Exec("GRANT SELECT ON `" + schema + "`.* TO " + account)
	require.NoError(t, err)
	config.User, config.Passwd = user, ""
	writer, err := sql.Open("mysql", config.FormatDSN())
	require.NoError(t, err)
	defer writer.Close()
	writer.SetMaxIdleConns(0)
	legacy, err := writer.Conn(ctx)
	require.NoError(t, err)
	defer legacy.Close()
	var sessionID int
	require.NoError(t, legacy.QueryRowContext(ctx, "SELECT CONNECTION_ID()").Scan(&sessionID))
	definerName := "fence_" + schema[len(schema)-16:]
	definerAccount := "'" + definerName + "'@'%'"
	processRole := "'fence_process_" + schema[len(schema)-16:] + "'"
	_, err = db.Exec("CREATE USER " + definerAccount)
	require.NoError(t, err)
	t.Cleanup(func() { _, err := db.Exec("DROP USER " + definerAccount); require.NoError(t, err) })
	_, err = db.Exec("CREATE ROLE " + processRole)
	require.NoError(t, err)
	t.Cleanup(func() { _, err := db.Exec("DROP ROLE " + processRole); require.NoError(t, err) })
	_, err = db.Exec("GRANT PROCESS ON *.* TO " + processRole)
	require.NoError(t, err)
	_, err = db.Exec("GRANT " + processRole + " TO " + definerAccount)
	require.NoError(t, err)
	_, err = db.Exec("SET DEFAULT ROLE " + processRole + " TO " + definerAccount)
	require.NoError(t, err)
	_, err = db.Exec("GRANT CREATE VIEW, DROP ON `" + schema + "`.* TO " + definerAccount)
	require.NoError(t, err)
	_, err = db.Exec("GRANT SELECT ON mysql.user TO " + definerAccount)
	require.NoError(t, err)
	_, err = db.Exec("GRANT SELECT ON performance_schema.processlist TO " + definerAccount)
	require.NoError(t, err)
	config.User = definerName
	definer, err := sql.Open("mysql", config.FormatDSN())
	require.NoError(t, err)
	defer definer.Close()
	ready, err := preflightTestFence(t, definer, user)
	require.NoError(t, err)
	require.True(t, ready, "preflight must accept a MySQL definer with PROCESS through a role")
	publishTestFence(t, definer, namespace, user)
	require.ErrorContains(t, gate.Check(ctx), "fence is inactive")

	_, err = db.Exec("ALTER USER " + account + " ACCOUNT LOCK")
	require.NoError(t, err)
	require.ErrorContains(t, writer.PingContext(ctx), "Account is locked")
	require.ErrorContains(t, gate.Check(ctx), "fence is inactive")
	require.NoError(t, legacy.Close())
	require.Eventually(t, func() bool {
		var sessions int
		return db.QueryRow("SELECT COUNT(*) FROM performance_schema.processlist WHERE ID=?", sessionID).Scan(&sessions) == nil && sessions == 0
	}, 2*time.Second, 10*time.Millisecond)
	require.NoError(t, gate.Check(ctx))

	replacement := scheduler.DeepCopy()
	replacement.UID = "new-scheduler-uid"
	_, err = kube.AppsV1().Deployments(namespace).Update(ctx, replacement, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.ErrorContains(t, gate.Check(ctx), "controller Deployment was replaced")
	_, err = kube.AppsV1().Deployments(namespace).Update(ctx, scheduler, metav1.UpdateOptions{})
	require.NoError(t, err)

	apiChecks := 0
	kube.PrependReactor("list", "pods", func(action kubetesting.Action) (bool, runtime.Object, error) {
		if action.(kubetesting.ListAction).GetListRestrictions().Labels.String() != "app=old-api" {
			return false, nil, nil
		}
		apiChecks++
		if apiChecks == 2 {
			_, err := db.Exec("ALTER USER " + account + " ACCOUNT UNLOCK")
			return true, &corev1.PodList{}, err
		}
		return false, nil, nil
	})
	_, err = mlmd.MigrateFenced(ctx, sourceClient(t), db, fixtureMigrationOptions, gate)
	require.ErrorContains(t, err, "fence is inactive")
	state, err := mlmd.ClassifyStartup(ctx, db, "mysql")
	require.NoError(t, err)
	require.Equal(t, mlmd.MigrationRequired, state, "the legacy table must survive a lost fence")
	var staged int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM tasks_migration_tmp").Scan(&staged))
	require.Positive(t, staged)
	_, err = db.Exec("ALTER USER " + account + " ACCOUNT LOCK")
	require.NoError(t, err)
	_, err = mlmd.MigrateFenced(ctx, sourceClient(t), db, fixtureMigrationOptions, gate)
	require.NoError(t, err)
}

func TestWaitForDeploymentPodsUsesFullSelector(t *testing.T) {
	const namespace = "kubeflow"
	deployment := fencedDeployment(namespace, "stage-scheduler")
	deployment.Spec.Selector = &metav1.LabelSelector{
		MatchLabels: map[string]string{"app": "scheduler"},
		MatchExpressions: []metav1.LabelSelectorRequirement{{
			Key: "workload", Operator: metav1.LabelSelectorOpIn, Values: []string{"recurring"},
		}},
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "terminating-scheduler", Namespace: namespace, DeletionTimestamp: &metav1.Time{Time: time.Now()},
		Labels: map[string]string{"app": "scheduler", "workload": "recurring"},
	}}
	for _, removePod := range []bool{false, true} {
		kube := kubefake.NewClientset(deployment, pod)
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		if removePod {
			require.NoError(t, kube.CoreV1().Pods(namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{}))
		}
		err := mlmd.WaitForDeploymentPods(ctx, kube, namespace, deployment.Name)
		cancel()
		if removePod {
			require.NoError(t, err)
		} else {
			require.ErrorIs(t, err, context.DeadlineExceeded)
		}
		for _, action := range kube.Actions() {
			if action.Matches("list", "pods") {
				require.Equal(t, "app=scheduler,workload in (recurring)", action.(kubetesting.ListAction).GetListRestrictions().Labels.String())
			}
		}
	}
}

const cutoverImageAnnotation = "pipelines.kubeflow.org/mlmd-cutover-image"
const apiImageContainerName = "ml-pipeline-api-server"

type cutoverImageFixture struct {
	image, index                      string
	amdDigest, armDigest, attestation string
	armManifest, armConfig            string
}

func newCutoverImageFixture() cutoverImageFixture {
	digest := func(raw string) string { return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(raw))) }
	manifest := func(config string) string {
		return fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"digest":%q}}`, config)
	}
	amd := manifest("sha256:" + strings.Repeat("a", 64))
	armConfig := "sha256:" + strings.Repeat("b", 64)
	arm := manifest(armConfig)
	attestation := "sha256:" + strings.Repeat("c", 64)
	amdDigest, armDigest := digest(amd), digest(arm)
	index := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[
	  {"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":%q,"platform":{"os":"linux","architecture":"amd64"}},
	  {"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":%q,"platform":{"os":"linux","architecture":"arm64","variant":"v8"}},
	  {"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":%q,"platform":{"os":"unknown","architecture":"unknown"}}
	]}`, amdDigest, armDigest, attestation)
	return cutoverImageFixture{
		image: "registry.example/kfp/api@" + digest(index), index: index,
		armManifest: arm, amdDigest: amdDigest,
		armDigest: armDigest, armConfig: armConfig, attestation: attestation,
	}
}

func cutoverImageEvidence(t *testing.T, index string, manifests map[string]string) string {
	t.Helper()
	evidence, err := json.Marshal(struct {
		Index     string            `json:"index"`
		Manifests map[string]string `json:"manifests,omitempty"`
	}{Index: index, Manifests: manifests})
	require.NoError(t, err)
	return string(evidence)
}

func TestMySQLDrainAcceptsVerifiedMixedImageIDs(t *testing.T) {
	ctx := context.Background()
	db, _, _, _ := releasedDatabase(t)
	installDrainFixtureFence(t, db)
	const namespace = "kubeflow"
	fixture := newCutoverImageFixture()
	deployment := fencedDeployment(namespace, "ml-pipeline")
	replicas := int32(2)
	deployment.Spec.Replicas = &replicas
	deployment.Status.Replicas, deployment.Status.UpdatedReplicas = replicas, replicas
	deployment.Spec.Template.Spec.Containers = []corev1.Container{{Name: apiImageContainerName, Image: fixture.image}}
	pod := func(name, id string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: map[string]string{"app": deployment.Name}},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: apiImageContainerName, Image: fixture.image}}},
			Status:     corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: apiImageContainerName, ImageID: id}}},
		}
	}
	amd := pod("amd64", "registry.example/kfp/api@"+fixture.amdDigest)
	arm := pod("arm64", "containerd://"+fixture.armConfig)
	kube := kubefake.NewClientset(deployment, fencedDeployment(namespace, "ml-pipeline-scheduledworkflow"), amd, arm)
	gate := mlmd.DrainGate{
		Database: db, Kubernetes: kube,
		Workflows: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), drainWorkflowListKinds),
		Namespace: namespace, Deployment: deployment.Name, PodName: amd.Name,
	}
	require.Error(t, gate.Check(ctx), "mismatched IDs still require approval from the pinned image index")
	setEvidence := func(evidence string) {
		deployment.Annotations = map[string]string{cutoverImageAnnotation: evidence}
		_, err := kube.AppsV1().Deployments(namespace).Update(ctx, deployment, metav1.UpdateOptions{})
		require.NoError(t, err)
	}
	evidence := cutoverImageEvidence(t, fixture.index, map[string]string{fixture.armDigest: fixture.armManifest})
	setEvidence(evidence)
	require.NoError(t, gate.Check(ctx), "both reported IDs belong to the same pinned index")

	setEvidence(cutoverImageEvidence(t, fixture.index, nil))
	require.ErrorContains(t, gate.Check(ctx), "outside the pinned API image index", "config IDs require the raw child manifest")
	setEvidence(evidence)
	arm.Status.ContainerStatuses[0].ImageID = "registry.example/kfp/api@" + fixture.attestation
	_, err := kube.CoreV1().Pods(namespace).UpdateStatus(ctx, arm, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Error(t, gate.Check(ctx), "an attestation is not a runnable platform image")
	arm.Status.ContainerStatuses[0].ImageID = "registry.example/kfp/api@" + fixture.armDigest
	_, err = kube.CoreV1().Pods(namespace).UpdateStatus(ctx, arm, metav1.UpdateOptions{})
	require.NoError(t, err)
	setEvidence(cutoverImageEvidence(t, fixture.index, nil))
	require.NoError(t, gate.Check(ctx), "manifest IDs need only the pinned index")

	arm.Spec.Containers[0].Image = "registry.example/kfp/api:old"
	_, err = kube.CoreV1().Pods(namespace).Update(ctx, arm, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.ErrorContains(t, gate.Check(ctx), "different image", "an old pod specification must be refused")
	arm.Spec.Containers[0].Image = fixture.image
	_, err = kube.CoreV1().Pods(namespace).Update(ctx, arm, metav1.UpdateOptions{})
	require.NoError(t, err)

	// Preflight checks the same metadata with zero replicas, before migration writes.
	for _, name := range []string{amd.Name, arm.Name} {
		require.NoError(t, kube.CoreV1().Pods(namespace).Delete(ctx, name, metav1.DeleteOptions{}))
	}
	gate.PodName = ""
	replicas = 0
	deployment.Status.Replicas, deployment.Status.UpdatedReplicas = 0, 0
	setEvidence(cutoverImageEvidence(t, fixture.index+" ", nil))
	require.ErrorContains(t, gate.Check(ctx), "index digest")
	setEvidence(cutoverImageEvidence(t, fixture.index, map[string]string{fixture.armDigest: fixture.armManifest + " "}))
	require.ErrorContains(t, gate.Check(ctx), "manifest digest")
	setEvidence(evidence)
	require.NoError(t, gate.Check(ctx))
}
