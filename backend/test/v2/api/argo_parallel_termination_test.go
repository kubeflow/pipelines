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

package api

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	runparams "github.com/kubeflow/pipelines/backend/api/v2beta1/go_http_client/run_client/run_service"
	"github.com/kubeflow/pipelines/backend/api/v2beta1/go_http_client/run_model"
	commonutil "github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/test/testutil"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func verifyParallelTermination(diagnosticRunID *string) {
	GinkgoHelper()
	pipelineFile := filepath.Join(pipelineFilesRootDir, "argo_compatibility", "parallel_termination.yaml")
	experiment := createExperiment(experimentName)
	pipeline := uploadAPipeline(pipelineFile, &testContext.Pipeline.PipelineGeneratedName)
	version := testutil.GetLatestPipelineVersion(pipelineClient, &pipeline.PipelineID)
	run := createPipelineRun(&pipeline.PipelineID, &version.PipelineVersionID, &experiment.ExperimentID, nil)
	*diagnosticRunID = run.RunID

	const branchLabel = "kfp-termination-branch"
	listExecutors := func(g Gomega) []corev1.Pod {
		pods, err := k8Client.CoreV1().Pods(testutil.GetNamespace()).List(context.Background(), metav1.ListOptions{
			LabelSelector: fmt.Sprintf("%s=%s,%s", commonutil.LabelKeyWorkflowRunId, run.RunID, branchLabel),
		})
		g.Expect(err).NotTo(HaveOccurred())
		return pods.Items
	}
	getState := func(g Gomega) run_model.V2beta1RuntimeState {
		current, err := runClient.Get(&runparams.RunServiceGetRunParams{RunID: run.RunID})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(current.State).NotTo(BeNil())
		return *current.State
	}

	// RUNNING can precede executor startup. Require both main containers in one snapshot.
	Eventually(func(g Gomega) {
		g.Expect(getState(g)).To(Equal(run_model.V2beta1RuntimeStateRUNNING))
		var running []string
		for _, pod := range listExecutors(g) {
			for _, container := range pod.Status.ContainerStatuses {
				if container.Name == "main" && container.State.Running != nil {
					running = append(running, pod.Labels[branchLabel])
				}
			}
		}
		g.Expect(running).To(ConsistOf("left", "right"))
	}, argoLifecycleTimeout, time.Second).Should(Succeed())

	Expect(runClient.Terminate(&runparams.RunServiceTerminateRunParams{RunID: run.RunID})).To(Succeed())
	Eventually(func(g Gomega) {
		g.Expect(getState(g)).To(BeElementOf(run_model.V2beta1RuntimeStateCANCELING, run_model.V2beta1RuntimeStateCANCELED))
	}, time.Minute, time.Second).Should(Succeed())

	// Argo can report a terminated workflow as failed. Retained pods must also be terminal.
	Eventually(func(g Gomega) {
		g.Expect(getState(g)).To(BeElementOf(run_model.V2beta1RuntimeStateCANCELED, run_model.V2beta1RuntimeStateFAILED))
		var terminated []string
		for _, pod := range listExecutors(g) {
			terminated = append(terminated, pod.Labels[branchLabel])
			g.Expect(pod.Status.Phase).To(BeElementOf(corev1.PodFailed, corev1.PodSucceeded), "executor %s", pod.Name)
		}
		g.Expect(terminated).To(ConsistOf("left", "right"))
	}, 2*time.Minute, time.Second).Should(Succeed())
}
