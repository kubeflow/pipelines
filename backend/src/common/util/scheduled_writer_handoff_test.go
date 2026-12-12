// Copyright 2026 The Kubeflow Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy at http://www.apache.org/licenses/LICENSE-2.0
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package util

import (
	"context"

	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func handoffFixtures() ([]*appsv1.Deployment, []*corev1.Pod) {
	var deployments []*appsv1.Deployment
	var pods []*corev1.Pod
	for _, name := range scheduleWriterDeployments {
		replicas := int32(1)
		deployments = append(deployments, &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kubeflow", UID: types.UID(name), ResourceVersion: "1", Generation: 1},
			Spec:       appsv1.DeploymentSpec{Replicas: &replicas},
			Status:     appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, UpdatedReplicas: 1},
		})
		uid := types.UID(name + "-pod")
		pods = append(pods, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: string(uid), Namespace: "kubeflow", UID: uid, ResourceVersion: "1",
			Labels:      map[string]string{"app": name},
			Annotations: map[string]string{scheduleWriterAnnotation: scheduleWriterProtocol + ":" + string(uid)},
		}})
	}
	for _, pod := range pods {
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		name := pod.Labels["app"]
		if name == "ml-pipeline" {
			name = "ml-pipeline-api-server"
		}
		pod.Spec.Containers = []corev1.Container{{Name: name, Image: "registry/writer:fixed"}}
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: name, Image: "registry/writer:fixed", ImageID: "sha256:fixed", ContainerID: "containerd://" + pod.Name, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
		claim, err := scheduleWriterClaim(pod)
		if err != nil {
			panic(err)
		}
		pod.Annotations[scheduleWriterAnnotation] = claim
	}
	for i, pod := range pods {
		deployment := deployments[i]
		deployment.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": pod.Labels["app"]}}
		deployment.Spec.Template = corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": pod.Labels["app"]}}, Spec: pod.Spec}
		controller := true
		pod.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: deployment.Name + "-rs", UID: types.UID(deployment.Name + "-rs"), Controller: &controller}}
	}
	return deployments, pods
}

func handoffClient(deployments []*appsv1.Deployment, pods []*corev1.Pod) *fake.Clientset {
	var objects []runtime.Object
	for _, role := range []string{"api", "controller"} {
		objects = append(objects, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "kubeflow", Name: scheduleWriterRegistry(role), ResourceVersion: "1"}})
	}
	for _, deployment := range deployments {
		objects = append(objects, deployment)
		controller := true
		objects = append(objects, &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: deployment.Name + "-rs", Namespace: deployment.Namespace, UID: types.UID(deployment.Name + "-rs"), OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: deployment.Name, UID: deployment.UID, Controller: &controller}}}})
	}
	for _, pod := range pods {
		objects = append(objects, pod)
	}
	return fake.NewSimpleClientset(objects...)
}

func TestManagedScheduleWritersFence(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func([]*appsv1.Deployment, []*corev1.Pod)
		ready  bool
	}{
		{name: "compatible rollout", ready: true},
		{name: "missing readiness", mutate: func(_ []*appsv1.Deployment, p []*corev1.Pod) { p[0].Status.Conditions = nil }},
		{name: "not ready", mutate: func(_ []*appsv1.Deployment, p []*corev1.Pod) {
			p[1].Status.Conditions[0].Status = corev1.ConditionFalse
		}},
		{name: "old API", mutate: func(_ []*appsv1.Deployment, p []*corev1.Pod) { p[0].Annotations = nil }},
		{name: "old controller", mutate: func(_ []*appsv1.Deployment, p []*corev1.Pod) { p[1].Annotations = nil }},
		{name: "stale UID claim", mutate: func(_ []*appsv1.Deployment, p []*corev1.Pod) {
			p[0].Annotations[scheduleWriterAnnotation] = scheduleWriterProtocol + ":old"
		}},
		{name: "terminating Pod cannot replace a desired replica", mutate: func(_ []*appsv1.Deployment, p []*corev1.Pod) { now := metav1.Now(); p[1].DeletionTimestamp = &now }},
		{name: "unobserved rollout", mutate: func(d []*appsv1.Deployment, _ []*corev1.Pod) { d[0].Generation++ }},
		{name: "old replicas retained", mutate: func(d []*appsv1.Deployment, _ []*corev1.Pod) { d[1].Status.Replicas++ }},
		{name: "updated replica missing", mutate: func(d []*appsv1.Deployment, _ []*corev1.Pod) { d[0].Status.UpdatedReplicas = 0 }},
		{name: "desired count not met", mutate: func(d []*appsv1.Deployment, _ []*corev1.Pod) { *d[0].Spec.Replicas = 2 }},
		{name: "zero desired with remaining Pod", mutate: func(d []*appsv1.Deployment, _ []*corev1.Pod) {
			*d[1].Spec.Replicas = 0
			d[1].Status.Replicas = 0
			d[1].Status.UpdatedReplicas = 0
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			deployments, pods := handoffFixtures()
			if test.mutate != nil {
				test.mutate(deployments, pods)
			}
			err := ManagedScheduleWritersReady(context.Background(), handoffClient(deployments, pods), "kubeflow")
			if test.ready {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestManagedScheduleWritersEmptyDeploymentAndMixedPods(t *testing.T) {
	deployments, pods := handoffFixtures()
	*deployments[1].Spec.Replicas = 0
	deployments[1].Status.Replicas = 0
	deployments[1].Status.UpdatedReplicas = 0
	require.NoError(t, ManagedScheduleWritersReady(context.Background(), handoffClient(deployments, pods[:1]), "kubeflow"))
	deployments, pods = handoffFixtures()
	old := pods[0].DeepCopy()
	old.Name = "old-api"
	old.UID = "old-api"
	old.Annotations = nil
	require.Error(t, ManagedScheduleWritersReady(context.Background(), handoffClient(deployments, append(pods, old)), "kubeflow"))
	require.Error(t, ManagedScheduleWritersReady(context.Background(), handoffClient(deployments, pods[:1]), "kubeflow"))
}

func TestManagedScheduleWritersRechecksDeployment(t *testing.T) {
	deployments, pods := handoffFixtures()
	client := handoffClient(deployments, pods)
	calls := 0
	client.PrependReactor("get", "deployments", func(action ktesting.Action) (bool, runtime.Object, error) {
		calls++
		if calls == 3 {
			changed := deployments[0].DeepCopy()
			changed.ResourceVersion = "2"
			return true, changed, nil
		}
		return false, nil, nil
	})
	require.ErrorContains(t, ManagedScheduleWritersReady(context.Background(), client, "kubeflow"), "changed during handoff")
}

func TestRegisterManagedScheduleWriterScopesClaims(t *testing.T) {
	ctx := context.Background()
	deployments, pods := handoffFixtures()
	pods[0].Annotations = nil
	client := handoffClient(deployments, pods)
	maps := client.CoreV1().ConfigMaps("kubeflow")
	claim, err := scheduleWriterClaim(pods[0])
	require.NoError(t, err)
	foreign, err := maps.Get(ctx, scheduleWriterRegistry("controller"), metav1.GetOptions{})
	require.NoError(t, err)
	foreign.Data = map[string]string{string(pods[0].UID): claim}
	_, err = maps.Update(ctx, foreign, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Error(t, ManagedScheduleWritersReady(ctx, client, "kubeflow"), "controller cannot register API")
	own, err := maps.Get(ctx, scheduleWriterRegistry("api"), metav1.GetOptions{})
	require.NoError(t, err)
	own.Data = map[string]string{"gone": "stale"}
	_, err = maps.Update(ctx, own, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, RegisterManagedScheduleWriter(ctx, client, "kubeflow", pods[0].Name))
	own, err = maps.Get(ctx, own.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, map[string]string{string(pods[0].UID): claim}, own.Data)
	require.NoError(t, ManagedScheduleWritersReady(ctx, client, "kubeflow"))
	for _, a := range client.Actions() {
		if a.GetResource().Resource == "pods" {
			require.Contains(t, []string{"get", "list"}, a.GetVerb())
		}
	}
}

func TestRegisterManagedScheduleWriterRejectsReplacement(t *testing.T) {
	deployments, pods := handoffFixtures()
	client := handoffClient(deployments, pods)
	client.PrependReactor("list", "pods", func(ktesting.Action) (bool, runtime.Object, error) {
		replaced := pods[0].DeepCopy()
		replaced.UID = "replacement"
		return true, &corev1.PodList{Items: []corev1.Pod{*replaced}}, nil
	})
	require.True(t, apierrors.IsConflict(RegisterManagedScheduleWriter(context.Background(), client, "kubeflow", pods[0].Name)))
}

func TestManagedScheduleWriterWaitRegistersBeforeFence(t *testing.T) {
	deployments, pods := handoffFixtures()
	pods[1].Annotations = nil
	client := handoffClient(deployments, pods)
	require.NoError(t, WaitForManagedScheduleWriters(context.Background(), client, "kubeflow", pods[1].Name, nil))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.Error(t, WaitForManagedScheduleWriters(ctx, client, "", "", nil))
}

func TestManagedScheduleWritersRejectsInheritedContainerClaim(t *testing.T) {
	for _, mutation := range []func(*corev1.Pod){
		func(p *corev1.Pod) { p.UID = "replacement-pod" },
		func(p *corev1.Pod) { p.Spec.Containers[0].Image = "registry/writer:old" },
		func(p *corev1.Pod) {
			p.Spec.Containers[0].Image = "registry/writer:old"
			p.Status.ContainerStatuses[0].Image = "registry/writer:old"
		},
		func(p *corev1.Pod) { p.Status.ContainerStatuses[0].ContainerID = "containerd://replacement" },
		func(p *corev1.Pod) { p.Status.ContainerStatuses[0].ImageID = "sha256:replacement" },
		func(p *corev1.Pod) { p.Status.ContainerStatuses[0].RestartCount++ },
		func(p *corev1.Pod) { p.Status.ContainerStatuses[0].State.Running = nil },
	} {
		deployments, pods := handoffFixtures()
		mutation(pods[0])
		require.Error(t, ManagedScheduleWritersReady(context.Background(), handoffClient(deployments, pods), "kubeflow"))
	}
	deployments, pods := handoffFixtures()
	pods[0].Spec.Containers[0].Image = "registry/writer:old"
	client := handoffClient(deployments, pods)
	require.Error(t, ManagedScheduleWritersReady(context.Background(), client, "kubeflow"))
	// A compatible process can attest its current incarnation again. The
	// requested image is hashed, but its name need not match runtime reporting.
	require.NoError(t, RegisterManagedScheduleWriter(context.Background(), client, "kubeflow", pods[0].Name))
	require.NoError(t, ManagedScheduleWritersReady(context.Background(), client, "kubeflow"))
}

func TestManagedScheduleWriterHandoffCachesOnlySuccess(t *testing.T) {
	deployments, pods := handoffFixtures()
	client := handoffClient(deployments, pods)
	ready := NewManagedScheduleWriterHandoff(client, "kubeflow", pods[0].Name)
	fail := true
	client.PrependReactor("get", "deployments", func(ktesting.Action) (bool, runtime.Object, error) {
		if fail {
			return true, nil, apierrors.NewServiceUnavailable("temporary outage")
		}
		return false, nil, nil
	})
	require.Error(t, ready(context.Background()))
	fail = false
	require.NoError(t, ready(context.Background()))
	calls := len(client.Actions())
	fail = true
	var wg sync.WaitGroup
	results := make(chan error, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- ready(context.Background())
		}()
	}
	wg.Wait()
	close(results)
	for err := range results {
		require.NoError(t, err)
	}
	require.Len(t, client.Actions(), calls, "completed handoff must not read Kubernetes again")
	// A replacement process must perform its own handoff.
	require.Error(t, NewManagedScheduleWriterHandoff(client, "kubeflow", pods[0].Name)(context.Background()))
}

func TestManagedScheduleWriterConfigurationFailsWithoutPolling(t *testing.T) {
	for _, test := range []struct {
		name, namespace, pod string
		forbidden            bool
	}{
		{name: "namespace missing", pod: "controller"},
		{name: "name missing", namespace: "kubeflow"},
		{name: "wrong pod name", namespace: "kubeflow", pod: "custom-hostname"},
		{name: "RBAC missing", namespace: "kubeflow", pod: "ml-pipeline-scheduledworkflow-pod", forbidden: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			deployments, pods := handoffFixtures()
			client := handoffClient(deployments, pods)
			if test.forbidden {
				client.PrependReactor("get", "pods", func(ktesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, test.pod, fmt.Errorf("denied"))
				})
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			err := WaitForManagedScheduleWriters(ctx, client, test.namespace, test.pod, func(error) { t.Error("configuration error entered retry loop") })
			require.Error(t, err)
			require.NoError(t, ctx.Err(), "configuration errors must return before polling timeout")
			require.Contains(t, err.Error(), "POD_NAME")
		})
	}
}

func TestManagedScheduleWriterTransientFailureStillWaits(t *testing.T) {
	deployments, pods := handoffFixtures()
	client := handoffClient(deployments, pods)
	client.PrependReactor("get", "pods", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewServiceUnavailable("retry")
	})
	ctx, cancel := context.WithCancel(context.Background())
	waits := 0
	err := WaitForManagedScheduleWriters(ctx, client, "kubeflow", pods[0].Name, func(error) { waits++; cancel() })
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, waits)
}

func TestManagedScheduleWriterRegistrationRaceRetries(t *testing.T) {
	deployments, pods := handoffFixtures()
	pods[0].Annotations = nil
	client := handoffClient(deployments, pods)
	client.PrependReactor("update", "configmaps", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, scheduleWriterRegistry("api"), fmt.Errorf("concurrent registration"))
	})
	ctx, cancel := context.WithCancel(context.Background())
	waits := 0
	err := WaitForManagedScheduleWriters(ctx, client, "kubeflow", pods[0].Name, func(err error) {
		require.True(t, apierrors.IsConflict(err))
		waits++
		cancel()
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, waits)
}

func TestManagedScheduleWriterHandoffCanceledWaiter(t *testing.T) {
	deployments, pods := handoffFixtures()
	client := handoffClient(deployments, pods)
	ready := NewManagedScheduleWriterHandoff(client, "kubeflow", pods[0].Name)
	started, release := make(chan struct{}), make(chan struct{})
	var first sync.Once
	client.PrependReactor("get", "deployments", func(ktesting.Action) (bool, runtime.Object, error) {
		first.Do(func() { close(started); <-release })
		return false, nil, nil
	})
	done := make(chan error, 1)
	go func() { done <- ready(context.Background()) }()
	<-started
	defer func() { close(release); require.NoError(t, <-done) }()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	waiter := make(chan error, 1)
	go func() { waiter <- ready(ctx) }()
	select {
	case err := <-waiter:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Error("canceled caller waited for another caller's Kubernetes request")
	}
}

func TestManagedScheduleWritersIgnoreCompletedPods(t *testing.T) {
	for _, phase := range []corev1.PodPhase{corev1.PodFailed, corev1.PodSucceeded} {
		t.Run(string(phase), func(t *testing.T) {
			deployments, pods := handoffFixtures()
			completed := pods[0].DeepCopy()
			completed.Name = "leftover-terminal-pod"
			completed.UID = "leftover"
			completed.Annotations = nil
			completed.Status.Phase = phase
			completed.Status.Reason = "Evicted"
			completed.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}
			pods = append(pods, completed)
			client := handoffClient(deployments, pods)
			require.NoError(t, ManagedScheduleWritersReady(context.Background(), client, "kubeflow"))
			require.Error(t, RegisterManagedScheduleWriter(context.Background(), client, "kubeflow", completed.Name))
			// The same leftover is a fence if it is not terminal.
			completed.Status.Phase = corev1.PodPending
			require.Error(t, ManagedScheduleWritersReady(context.Background(), handoffClient(deployments, pods), "kubeflow"))
		})
	}
}

func TestManagedScheduleWriterRuntimeImageNames(t *testing.T) {
	for _, test := range []struct{ name, requested, reported string }{
		{"short image", "kfp-api-server:2.18.0", "docker.io/library/kfp-api-server:2.18.0"},
		{"tag resolved to digest", "mirror.example/kfp:release", "mirror.example/kfp@sha256:resolved"},
		{"digest pin", "ghcr.io/kubeflow/kfp-api-server@sha256:pinned", "runtime-cache/kfp:resolved"},
	} {
		t.Run(test.name, func(t *testing.T) {
			deployments, pods := handoffFixtures()
			pods[0].Annotations = nil
			pods[0].Spec.Containers[0].Image = test.requested
			pods[0].Status.ContainerStatuses[0].Image = test.reported
			client := handoffClient(deployments, pods)
			require.NoError(t, RegisterManagedScheduleWriter(context.Background(), client, "kubeflow", pods[0].Name))
			require.NoError(t, ManagedScheduleWritersReady(context.Background(), client, "kubeflow"))
			pod, err := client.CoreV1().Pods("kubeflow").Get(context.Background(), pods[0].Name, metav1.GetOptions{})
			require.NoError(t, err)
			pod.Status.ContainerStatuses[0].ContainerID = "containerd://replacement"
			_, err = client.CoreV1().Pods("kubeflow").UpdateStatus(context.Background(), pod, metav1.UpdateOptions{})
			require.NoError(t, err)
			require.Error(t, ManagedScheduleWritersReady(context.Background(), client, "kubeflow"))
		})
	}
}

func TestManagedScheduleWriterRegistrationRequiresRuntimeIdentity(t *testing.T) {
	for _, mutate := range []func(*corev1.Pod){
		func(p *corev1.Pod) { p.Status.ContainerStatuses[0].ImageID = "" },
		func(p *corev1.Pod) { p.Status.ContainerStatuses[0].ContainerID = "" },
		func(p *corev1.Pod) { p.Status.ContainerStatuses[0].State.Running = nil },
	} {
		deployments, pods := handoffFixtures()
		pods[0].Annotations = nil
		mutate(pods[0])
		require.Error(t, RegisterManagedScheduleWriter(context.Background(), handoffClient(deployments, pods), "kubeflow", pods[0].Name))
	}
}

func TestManagedScheduleWriterWaitsForMissingDeployment(t *testing.T) {
	for _, missing := range scheduleWriterDeployments {
		t.Run(missing, func(t *testing.T) {
			t.Parallel()
			deployments, pods := handoffFixtures()
			client := handoffClient(deployments, pods)
			deployment, err := client.AppsV1().Deployments("kubeflow").Get(context.Background(), missing, metav1.GetOptions{})
			require.NoError(t, err)
			require.NoError(t, client.AppsV1().Deployments("kubeflow").Delete(context.Background(), missing, metav1.DeleteOptions{}))
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			waits := 0
			err = WaitForManagedScheduleWriters(ctx, client, "kubeflow", pods[1].Name, func(err error) {
				waits++
				require.Contains(t, err.Error(), missing)
				require.Contains(t, err.Error(), "waiting for installation or rollout")
				_, createErr := client.AppsV1().Deployments("kubeflow").Create(ctx, deployment, metav1.CreateOptions{})
				require.NoError(t, createErr)
			})
			require.NoError(t, err, "handoff must recover without restarting the controller")
			require.Equal(t, 1, waits)
		})
	}
}

func TestManagedScheduleWriterDeploymentDisappearsDuringRecheck(t *testing.T) {
	deployments, pods := handoffFixtures()
	client := handoffClient(deployments, pods)
	reads := 0
	client.PrependReactor("get", "deployments", func(action ktesting.Action) (bool, runtime.Object, error) {
		reads++
		if reads == len(scheduleWriterDeployments)+1 {
			name := action.(ktesting.GetAction).GetName()
			return true, nil, apierrors.NewNotFound(schema.GroupResource{Group: "apps", Resource: "deployments"}, name)
		}
		return false, nil, nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	waits := 0
	err := WaitForManagedScheduleWriters(ctx, client, "kubeflow", pods[1].Name, func(err error) {
		require.Contains(t, err.Error(), "disappeared during handoff")
		waits++
		cancel()
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, waits)
}

func TestManagedScheduleWriterInvalidRegistryUpdateIsTerminal(t *testing.T) {
	deployments, pods := handoffFixtures()
	pods[0].Annotations = nil
	client := handoffClient(deployments, pods)
	client.PrependReactor("update", "configmaps", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewInvalid(schema.GroupKind{Kind: "ConfigMap"}, scheduleWriterRegistry("api"), field.ErrorList{field.Invalid(field.NewPath("metadata", "annotations"), "invalid", "admission rejected")})
	})
	err := WaitForManagedScheduleWriters(context.Background(), client, "kubeflow", pods[0].Name, func(error) { t.Fatal("invalid registration retried") })
	require.True(t, apierrors.IsInvalid(err))
}

func TestManagedScheduleWritersTerminatingPeer(t *testing.T) {
	deployments, pods := handoffFixtures()
	old := pods[0].DeepCopy()
	old.Name = "old-api"
	old.UID = "old-api"
	claim, err := scheduleWriterClaim(old)
	require.NoError(t, err)
	old.Annotations[scheduleWriterAnnotation] = claim
	now := metav1.Now()
	old.DeletionTimestamp = &now
	old.Status.Conditions = nil
	pods = append(pods, old)
	require.NoError(t, ManagedScheduleWritersReady(context.Background(), handoffClient(deployments, pods), "kubeflow"))
	// A 3.0 peer registers in the role registry instead of a 2.18 annotation.
	old.Annotations = nil
	client := handoffClient(deployments, pods)
	maps := client.CoreV1().ConfigMaps("kubeflow")
	registry, err := maps.Get(context.Background(), scheduleWriterRegistry("api"), metav1.GetOptions{})
	require.NoError(t, err)
	registry.Data = map[string]string{string(old.UID): claim}
	_, err = maps.Update(context.Background(), registry, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, ManagedScheduleWritersReady(context.Background(), client, "kubeflow"))
	require.Error(t, RegisterManagedScheduleWriter(context.Background(), client, "kubeflow", old.Name))
	old.Annotations = map[string]string{scheduleWriterAnnotation: claim}
	old.Status.ContainerStatuses[0].RestartCount++
	require.Error(t, ManagedScheduleWritersReady(context.Background(), handoffClient(deployments, pods), "kubeflow"))
	old.Annotations = nil
	require.Error(t, ManagedScheduleWritersReady(context.Background(), handoffClient(deployments, pods), "kubeflow"))
}

func TestManagedScheduleWritersExitedPeer(t *testing.T) {
	deployments, pods := handoffFixtures()
	now := metav1.Now()
	for _, writer := range pods {
		t.Run(writer.Name, func(t *testing.T) {
			old := writer.DeepCopy()
			old.Name = "draining-" + writer.Name
			old.UID = types.UID(old.Name)
			old.Annotations = nil
			old.DeletionTimestamp = &now
			old.Status.Conditions = nil
			old.Status.Phase = corev1.PodRunning
			old.Spec.Containers = append(old.Spec.Containers, corev1.Container{Name: "istio-proxy"})
			old.Status.ContainerStatuses = append(old.Status.ContainerStatuses, corev1.ContainerStatus{
				Name: "istio-proxy", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			})
			check := func() error {
				client := handoffClient(deployments, append(pods, old))
				return ManagedScheduleWritersReady(context.Background(), client, "kubeflow")
			}

			// Only the writer's current state proves it cannot write.
			exited := corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}
			sidecar := &old.Status.ContainerStatuses[1]
			sidecar.State = exited
			require.Error(t, check())
			sidecar.State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
			status := &old.Status.ContainerStatuses[0]
			status.LastTerminationState = exited
			require.Error(t, check())
			status.State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{}}
			require.Error(t, check())
			status.State = exited
			require.NoError(t, check())
			old.DeletionTimestamp = nil
			require.Error(t, check())
		})
	}
}
