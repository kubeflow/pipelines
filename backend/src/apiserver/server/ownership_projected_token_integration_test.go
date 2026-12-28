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

package server

import (
	"bytes"
	"context"
	"os"
	"testing"
	"time"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/auth"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/remotecommand"
)

// TestOwnershipReadsWithLiveProjectedToken uses a disposable namespace in an
// explicitly supplied cluster. By default, tokens are read from the projected volume into
// memory and are never written to a fixture or included in assertion messages.
func TestOwnershipReadsWithLiveProjectedToken(t *testing.T) {
	path := os.Getenv("KFP_LIVE_PROJECTED_TOKEN_KUBECONFIG")
	if path == "" {
		t.Skip("set KFP_LIVE_PROJECTED_TOKEN_KUBECONFIG to a disposable Kubernetes cluster")
	}
	config, err := clientcmd.BuildConfigFromFlags("", path)
	require.NoError(t, err)
	kube, err := kubernetes.NewForConfig(config)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	ns, err := kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "ownership-token-"}}, metav1.CreateOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = kube.CoreV1().Namespaces().Delete(context.Background(), ns.Name, metav1.DeleteOptions{}) })
	viper.Set(common.MultiUserMode, true)
	t.Cleanup(func() { viper.Set(common.MultiUserMode, false) })
	clients, manager, run := initWithOneTimeRunV2(t)
	defer clients.Close()
	taskID := seedRunningTask(t, manager, run.UUID, "projected-readable")
	for _, table := range []string{"run_details", "experiments"} {
		_, err = clients.DB().Exec("UPDATE "+table+" SET Namespace = ?", ns.Name)
		require.NoError(t, err)
	}
	run.Namespace = ns.Name
	_, err = kube.CoreV1().ServiceAccounts(ns.Name).Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "runner"}}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = kube.RbacV1().Roles(ns.Name).Create(ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "read-runs"}, Rules: []rbacv1.PolicyRule{{APIGroups: []string{common.RbacPipelinesGroup}, Resources: []string{"runs"}, Verbs: []string{"get", "list"}}}}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = kube.RbacV1().RoleBindings(ns.Name).Create(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "read-runs"}, RoleRef: rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: "read-runs"}, Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: "runner", Namespace: ns.Name}}}, metav1.CreateOptions{})
	require.NoError(t, err)
	expiration := int64(600)
	no := false
	pod, err := kube.CoreV1().Pods(ns.Name).Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "projected-reader"}, Spec: corev1.PodSpec{
		ServiceAccountName: "runner", AutomountServiceAccountToken: &no,
		Containers: []corev1.Container{{Name: "reader", Image: "busybox:1.37.0", ImagePullPolicy: corev1.PullIfNotPresent, Command: []string{"sleep", "600"}, VolumeMounts: []corev1.VolumeMount{{Name: "run-token", MountPath: "/run/ownership", ReadOnly: true}}}},
		Volumes:    []corev1.Volume{{Name: "run-token", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Audience: common.TokenAudienceForRun(run.UUID), ExpirationSeconds: &expiration, Path: "token"}}}}}}},
	}}, metav1.CreateOptions{})
	require.NoError(t, err)

	var token bytes.Buffer
	if os.Getenv("KFP_LIVE_PROJECTED_TOKEN_SOURCE") == "tokenrequest" {
		// This is the same pod-bound TokenRequest API used by the kubelet for
		// projected volumes. It permits live authentication tests without a node.
		issued, issueErr := kube.CoreV1().ServiceAccounts(ns.Name).CreateToken(ctx, "runner", &authenticationv1.TokenRequest{
			Spec: authenticationv1.TokenRequestSpec{Audiences: []string{common.TokenAudienceForRun(run.UUID)}, ExpirationSeconds: &expiration,
				BoundObjectRef: &authenticationv1.BoundObjectReference{APIVersion: "v1", Kind: "Pod", Name: pod.Name, UID: pod.UID}},
		}, metav1.CreateOptions{})
		require.NoError(t, issueErr)
		token.WriteString(issued.Status.Token)
	} else {
		err = wait.PollUntilContextTimeout(ctx, time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
			current, e := kube.CoreV1().Pods(ns.Name).Get(ctx, pod.Name, metav1.GetOptions{})
			if e != nil {
				return false, e
			}
			for _, c := range current.Status.Conditions {
				if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
					return true, nil
				}
			}
			return false, nil
		})
		require.NoError(t, err)
		request := kube.CoreV1().RESTClient().Post().Resource("pods").Namespace(ns.Name).Name(pod.Name).SubResource("exec").VersionedParams(&corev1.PodExecOptions{Container: "reader", Command: []string{"cat", "/run/ownership/token"}, Stdout: true}, scheme.ParameterCodec)
		executor, err := remotecommand.NewSPDYExecutor(config, "POST", request.URL())
		require.NoError(t, err)
		require.NoError(t, executor.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: &token}))

	}
	require.NotZero(t, token.Len())
	clients.AuthenticatorsFake = auth.GetAuthenticators(kube.AuthenticationV1().TokenReviews())
	clients.SubjectAccessReviewClientFake = kube.AuthorizationV1().SubjectAccessReviews()
	runs := &countingRunServerStore{RunStoreInterface: clients.RunStore()}
	clients.SetRunStore(runs)
	server := createRunServer(resource.NewResourceManager(clients, &resource.ResourceManagerOptions{}))
	for _, operation := range []string{"full run", "task", "bound cache"} {
		t.Run(operation, func(t *testing.T) {
			runs.getRunCalls = 0
			runs.hydrateTaskHistory = nil
			requestCtx := metadata.NewIncomingContext(ctx, metadata.Pairs("authorization", "Bearer "+token.String(), auth.BoundRunIDMetadataKey, run.UUID))
			switch operation {
			case "full run":
				full := apiv2.GetRunRequest_FULL
				response, e := server.GetRun(requestCtx, &apiv2.GetRunRequest{RunId: run.UUID, View: &full})
				require.NoError(t, e)
				require.NotEmpty(t, response.GetTasks())
			case "task":
				response, e := server.GetTask(requestCtx, &apiv2.GetTaskRequest{RunId: run.UUID, TaskId: taskID})
				require.NoError(t, e)
				require.Equal(t, taskID, response.GetTaskId())
			case "bound cache":
				_, e := server.FindCachedTask(requestCtx, &apiv2.FindCachedTaskRequest{Namespace: run.Namespace, CacheFingerprint: "absent"})
				require.NoError(t, e)
				require.Empty(t, runs.hydrateTaskHistory)
			}
			require.Equal(t, 1, runs.getRunCalls)
		})
	}

	t.Run("denied full run does not hydrate", func(t *testing.T) {
		require.NoError(t, kube.RbacV1().RoleBindings(ns.Name).Delete(ctx, "read-runs", metav1.DeleteOptions{}))
		err = wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 10*time.Second, true, func(ctx context.Context) (bool, error) {
			result, e := kube.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{User: "system:serviceaccount:" + ns.Name + ":runner", ResourceAttributes: &authorizationv1.ResourceAttributes{Namespace: ns.Name, Group: common.RbacPipelinesGroup, Resource: "runs", Verb: "get"}}}, metav1.CreateOptions{})
			if e != nil {
				return false, e
			}
			return !result.Status.Allowed, nil
		})
		require.NoError(t, err)
		runs.getRunCalls = 0
		runs.hydrateTaskHistory = nil
		full := apiv2.GetRunRequest_FULL
		requestCtx := metadata.NewIncomingContext(ctx, metadata.Pairs("authorization", "Bearer "+token.String()))
		response, e := server.GetRun(requestCtx, &apiv2.GetRunRequest{RunId: run.UUID, View: &full})
		require.Nil(t, response)
		require.True(t, util.IsUserErrorCodeMatch(e, codes.PermissionDenied))
		require.Equal(t, 1, runs.getRunCalls)
		require.Empty(t, runs.hydrateTaskHistory)
	})
	token.Reset()
}
