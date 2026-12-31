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

package util

import (
	"fmt"
	"strings"
	"testing"

	argoerrors "github.com/argoproj/argo-workflows/v4/errors"
	workflowapi "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/workflow/validate"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func validationLeafWorkflow() *Workflow {
	return NewWorkflow(&workflowapi.Workflow{Spec: workflowapi.WorkflowSpec{
		Entrypoint: "echo",
		Templates: []workflowapi.Template{{
			Name:      "echo",
			Container: &corev1.Container{Image: "busybox", Command: []string{"echo"}},
		}},
	}})
}

func TestWorkflowValidationRejectsExternalReferences(t *testing.T) {
	w := validationLeafWorkflow()
	w.Spec.TemplateDefaults = &workflowapi.Template{DAG: &workflowapi.DAGTemplate{
		Tasks: []workflowapi.DAGTask{{Name: "remote", TemplateRef: &workflowapi.TemplateRef{Name: "external"}}},
	}}
	err := w.Validate(false, false)
	require.ErrorContains(t, err, "external workflow template references")
	require.True(t, IsUserErrorCodeMatch(err, codes.InvalidArgument))
}

func TestWorkflowValidationDoesNotEvaluateExpressions(t *testing.T) {
	// Argo rejects a bare numeric timeout. The API must never evaluate an
	// expression into one while checking the structure of a compiled workflow.
	workflow := validationLeafWorkflow()
	workflow.Spec.Templates[0].Timeout = "2"
	require.ErrorContains(t, workflow.Validate(false, false), "invalid duration")
	workflow.Spec.Templates[0].Timeout = "{{=1 + 1}}"
	before := workflow.DeepCopy()
	require.NoError(t, workflow.Validate(false, false))
	require.Equal(t, before, workflow.Workflow)
}

func TestWorkflowValidationDeadlineExpression(t *testing.T) {
	w := validationLeafWorkflow()
	deadline := intstr.FromString("{{=1 + 1}}")
	w.Spec.Templates[0].ActiveDeadlineSeconds = &deadline
	before := w.DeepCopy()
	require.NoError(t, validate.Workflow(ArgoContext(), nil, nil, w.DeepCopy(), nil, validate.Opts{}))
	require.NoError(t, w.Validate(false, false))
	require.Equal(t, before, w.Workflow)
}

func TestWorkflowValidationPreservesOriginal(t *testing.T) {
	workflow := validationLeafWorkflow()
	workflow.Spec.PodMetadata = &workflowapi.Metadata{Labels: map[string]string{"global": "true"}}
	workflow.Spec.Templates[0].Metadata.Labels = map[string]string{"local": "true"}
	workflow.Labels = map[string]string{"where": "here"}
	workflow.Spec.Templates[0].Container.Args = []string{"{{workflow.labels.where}}"}
	before := workflow.DeepCopy()
	check, err := workflow.validationCopy()
	require.NoError(t, err)
	require.Nil(t, check.Spec.PodMetadata)
	require.Empty(t, check.Spec.Templates[0].Metadata)
	require.Equal(t, workflow.Labels, check.Labels)
	require.NoError(t, workflow.Validate(false, false))
	require.Equal(t, before, workflow.Workflow)
}

func TestWorkflowValidationPodMetadataReferences(t *testing.T) {
	const missing = "{{inputs.parameters.missing}}"
	w := validationLeafWorkflow()
	w.Spec.PodMetadata = &workflowapi.Metadata{Annotations: map[string]string{"source": missing}}
	require.ErrorContains(t, w.Validate(false, false), "failed to resolve")

	// A local value overrides the global annotation before substitution.
	w.Spec.Templates[0].Metadata.Annotations = map[string]string{"source": "local"}
	require.NoError(t, w.Validate(false, false))
	w.Spec.PodMetadata = nil
	w.Spec.Templates[0].Metadata.Labels = map[string]string{missing: "value"}
	require.ErrorContains(t, w.Validate(false, false), "failed to resolve")
}

func TestWorkflowValidationChecksEmbeddedReferences(t *testing.T) {
	// Match the submitted workflow for references embedded in compiler arguments.
	const payload = `{"message":"{{inputs.parameters.text}}"}`
	for _, name := range []string{"kubernetes-worker", "implementations-importer"} {
		t.Run(name, func(t *testing.T) {
			workflow := validationLeafWorkflow()
			workflow.Spec.Arguments.Parameters = []workflowapi.Parameter{{Name: name, Value: workflowapi.AnyStringPtr(payload)}}
			workflow.Spec.Templates[0].Container.Args = []string{"{{workflow.parameters." + name + "}}"}
			before := workflow.DeepCopy()
			full := validate.Workflow(ArgoContext(), nil, nil, workflow.DeepCopy(), nil, validate.Opts{})
			err := workflow.Validate(false, false)
			require.Equal(t, full == nil, err == nil, "submitted workflow: %v, validation copy: %v", full, err)
			require.Equal(t, before, workflow.Workflow)
		})
	}
	for _, name := range []string{"runtime-config", "pod-metadata-annotation-val"} {
		t.Run(name, func(t *testing.T) {
			workflow := validationLeafWorkflow()
			workflow.Spec.Entrypoint = "main"
			workflow.Spec.Templates[0].Inputs.Parameters = []workflowapi.Parameter{{Name: name}}
			workflow.Spec.Templates[0].Container.Args = []string{"{{inputs.parameters." + name + "}}"}
			workflow.Spec.Templates = append(workflow.Spec.Templates, workflowapi.Template{
				Name: "main",
				DAG: &workflowapi.DAGTemplate{Tasks: []workflowapi.DAGTask{{
					Name: "print", Template: "echo",
					Arguments: workflowapi.Arguments{Parameters: []workflowapi.Parameter{{Name: name, Value: workflowapi.AnyStringPtr(payload)}}},
				}}},
			})
			before := workflow.DeepCopy()
			full := validate.Workflow(ArgoContext(), nil, nil, workflow.DeepCopy(), nil, validate.Opts{})
			err := workflow.Validate(false, false)
			require.Equal(t, full == nil, err == nil, "submitted workflow: %v, validation copy: %v", full, err)
			require.Equal(t, before, workflow.Workflow)
		})
	}
}

func TestWorkflowValidationChecksStructure(t *testing.T) {
	workflow := validationLeafWorkflow()
	workflow.Spec.Templates[0].Container.Args = []string{"{{workflow.parameters.kubernetes-missing}}"}
	require.ErrorContains(t, workflow.Validate(false, false), "failed to resolve")
	workflow.Spec.Templates[0].Container.Args = nil
	workflow.Spec.Arguments.Parameters = []workflowapi.Parameter{{Name: "kubernetes-worker"}}
	require.ErrorContains(t, workflow.Validate(false, false), "required")
	param := &workflow.Spec.Arguments.Parameters[0]
	param.Enum = []workflowapi.AnyString{"allowed"}
	param.Value = workflowapi.AnyStringPtr("other")
	require.ErrorContains(t, workflow.Validate(false, false), "enum")
	param.Value = workflowapi.AnyStringPtr("allowed")
	require.NoError(t, workflow.Validate(false, false))
}

func TestWorkflowValidationBatches(t *testing.T) {
	w := validationLeafWorkflow()
	w.Spec.Entrypoint = "main"
	dag := &workflowapi.DAGTemplate{}
	w.Spec.Templates = append(w.Spec.Templates, workflowapi.Template{
		Name: "main", DAG: dag, RetryStrategy: &workflowapi.RetryStrategy{},
	})
	previous := ""
	for i := range validationBatchSize + 1 {
		task := workflowapi.DAGTask{Name: fmt.Sprintf("stage-%d", i), Template: "echo"}
		if previous != "" {
			task.Depends = previous + ".Succeeded"
		}
		dag.Tasks = append(dag.Tasks, task)
		previous = task.Name
	}
	t.Run("nested DAG forwards inputs to a later task", func(t *testing.T) {
		wf := w.DeepCopy()
		wf.Spec.Entrypoint = "root"
		caller := workflowapi.DAGTask{Name: "invoke", Template: "main"}
		caller.Arguments.Parameters = []workflowapi.Parameter{{Name: "timeout", Value: workflowapi.AnyStringPtr("60")}}
		wf.Spec.Templates = append(wf.Spec.Templates, workflowapi.Template{Name: "root", DAG: &workflowapi.DAGTemplate{Tasks: []workflowapi.DAGTask{caller}}})
		nested := &wf.Spec.Templates[1]
		nested.Inputs.Parameters = []workflowapi.Parameter{{Name: "timeout"}}
		echo := &wf.Spec.Templates[0]
		echo.Inputs.Parameters = []workflowapi.Parameter{{Name: "timeout"}}
		echo.Timeout = "{{inputs.parameters.timeout}}"
		for i := range nested.DAG.Tasks {
			timeout := "60s"
			if i == validationBatchSize {
				timeout = "{{inputs.parameters.timeout}}"
			}
			nested.DAG.Tasks[i].Arguments.Parameters = []workflowapi.Parameter{{Name: "timeout", Value: workflowapi.AnyStringPtr(timeout)}}
		}
		check, err := NewWorkflow(wf).validationCopy()
		require.NoError(t, err)
		require.Len(t, check.GetTemplateByName("main").DAG.Tasks, validationBatchSize+1)
		// Argo versions may validate a nested DAG with fake inputs first.
		// Preserve the full DAG and compare against the pinned validator.
		full := validate.Workflow(ArgoContext(), nil, nil, wf.DeepCopy(), nil, validate.Opts{})
		require.Equal(t, full == nil, NewWorkflow(wf).Validate(false, false) == nil)
	})
	t.Run("arguments on later calls to a shared template", func(t *testing.T) {
		wf := w.DeepCopy()
		echo := &wf.Spec.Templates[0]
		echo.Inputs.Parameters = []workflowapi.Parameter{{Name: "timeout"}}
		echo.Timeout = "{{inputs.parameters.timeout}}"
		tasks := wf.GetTemplateByName("main").DAG.Tasks
		for i := range tasks {
			tasks[i].Arguments.Parameters = []workflowapi.Parameter{{Name: "timeout", Value: workflowapi.AnyStringPtr("60s")}}
		}
		require.NoError(t, NewWorkflow(wf).Validate(false, false))

		// The template is valid. Only the last call supplies a timeout without units.
		tasks[len(tasks)-1].Arguments.Parameters[0].Value = workflowapi.AnyStringPtr("60")
		require.ErrorContains(t, validate.Workflow(ArgoContext(), nil, nil, wf.DeepCopy(), nil, validate.Opts{}), "invalid duration")
		require.ErrorContains(t, NewWorkflow(wf).Validate(false, false), "invalid duration")
	})
	t.Run("template defaults", func(t *testing.T) {
		wf := w.DeepCopy()
		wf.Spec.TemplateDefaults = &workflowapi.Template{Container: &corev1.Container{Image: "busybox"}}
		wf.GetTemplateByName("echo").Container.Image = ""
		require.NoError(t, validate.Workflow(ArgoContext(), nil, nil, wf.DeepCopy(), nil, validate.Opts{}))
		check, err := NewWorkflow(wf).validationCopy()
		require.NoError(t, err)
		require.Equal(t, len(wf.Spec.Templates)+1, len(check.Spec.Templates))
		require.NoError(t, NewWorkflow(wf).Validate(false, false))
		wf.Spec.TemplateDefaults.Container.Image = ""
		require.Error(t, NewWorkflow(wf).Validate(false, false))
	})
	t.Run("exit handler scope", func(t *testing.T) {
		wf := w.DeepCopy()
		wf.Spec.OnExit = "echo"
		wf.GetTemplateByName("main").DAG.Tasks[validationBatchSize].When = "{{workflow.failures}} != []"
		require.ErrorContains(t, validate.Workflow(ArgoContext(), nil, nil, wf.DeepCopy(), nil, validate.Opts{}), "workflow.failures")
		require.ErrorContains(t, NewWorkflow(wf).Validate(false, false), "workflow.failures")
	})
	t.Run("retry scope", func(t *testing.T) {
		wf := w.DeepCopy()
		wf.GetTemplateByName("main").DAG.Tasks[validationBatchSize].When = "{{retries}} == 0"
		require.NoError(t, validate.Workflow(ArgoContext(), nil, nil, wf.DeepCopy(), nil, validate.Opts{}))
		require.NoError(t, NewWorkflow(wf).Validate(false, false))
	})
	t.Run("task names are not references", func(t *testing.T) {
		wf := w.DeepCopy()
		tasks := wf.GetTemplateByName("main").DAG.Tasks
		tasks[0].Name = "prepare-tasks"
		tasks[1].Depends = "prepare-tasks.Succeeded"
		check, err := NewWorkflow(wf).validationCopy()
		require.NoError(t, err)
		require.Equal(t, len(wf.Spec.Templates)+1, len(check.Spec.Templates))
		require.Len(t, check.GetTemplateByName("main").DAG.Tasks, validationBatchSize)
		require.Len(t, tasks, validationBatchSize+1)
	})
	t.Run("local exit hook", func(t *testing.T) {
		wf := w.DeepCopy()
		tasks := wf.GetTemplateByName("main").DAG.Tasks
		tasks[validationBatchSize].Hooks = workflowapi.LifecycleHooks{
			workflowapi.ExitLifecycleEvent: {Template: "echo"},
		}
		check, err := NewWorkflow(wf).validationCopy()
		require.NoError(t, err)
		require.Equal(t, len(wf.Spec.Templates)+1, len(check.Spec.Templates))
		require.Equal(t, tasks[validationBatchSize].Hooks, check.Spec.Templates[2].DAG.Tasks[0].Hooks)
		require.NoError(t, NewWorkflow(wf).Validate(false, false))
	})
	t.Run("existing template name", func(t *testing.T) {
		wf := w.DeepCopy()
		wf.Spec.Templates[0].Name = validationBatchPrefix + "2"
		for i := range wf.Spec.Templates[1].DAG.Tasks {
			wf.Spec.Templates[1].DAG.Tasks[i].Template = wf.Spec.Templates[0].Name
		}
		check, err := NewWorkflow(wf).validationCopy()
		require.NoError(t, err)
		require.Equal(t, len(wf.Spec.Templates)+1, len(check.Spec.Templates))
		require.NoError(t, NewWorkflow(wf).Validate(false, false))
	})
	t.Run("missing template stays unresolved", func(t *testing.T) {
		wf := w.DeepCopy()
		wf.GetTemplateByName("main").DAG.Tasks[0].Template = validationBatchPrefix + "2"
		require.ErrorContains(t, NewWorkflow(wf).Validate(false, false), "undefined")
	})
	t.Run("dynamic template stays unresolved", func(t *testing.T) {
		wf := w.DeepCopy()
		wf.Spec.Arguments.Parameters = []workflowapi.Parameter{{Name: "part", Value: workflowapi.AnyStringPtr("batch")}}
		wf.GetTemplateByName("main").DAG.Tasks[0].Template = "kfp-validation-{{workflow.parameters.part}}-2"
		require.ErrorContains(t, validate.Workflow(ArgoContext(), nil, nil, wf.DeepCopy(), nil, validate.Opts{}), "undefined")
		require.ErrorContains(t, NewWorkflow(wf).Validate(false, false), "undefined")
	})
	t.Run("cycle keeps Argo error type", func(t *testing.T) {
		wf := w.DeepCopy()
		wf.GetTemplateByName("main").DAG.Tasks[0].Depends = previous + ".Succeeded"
		var argoError argoerrors.ArgoError
		require.ErrorAs(t, NewWorkflow(wf).Validate(false, false), &argoError)
		require.Equal(t, argoerrors.CodeBadRequest, argoError.Code())
	})
}

func TestWorkflowValidationExitGateBatches(t *testing.T) {
	w := validationLeafWorkflow()
	w.Spec.Entrypoint = "main"
	dag := &workflowapi.DAGTemplate{}
	w.Spec.Templates = append(w.Spec.Templates, workflowapi.Template{Name: "main", DAG: dag})
	for i := range validationBatchSize {
		task := workflowapi.DAGTask{Name: fmt.Sprintf("stage-%d", i), Template: "echo"}
		if i > 0 {
			task.Depends = dag.Tasks[i-1].Name + ".Succeeded"
		}
		dag.Tasks = append(dag.Tasks, task)
	}
	const first = "(stage-0.Succeeded || stage-0.Failed || stage-0.Errored || stage-0.Skipped || stage-0.Omitted)"
	last := dag.Tasks[len(dag.Tasks)-1].Name
	clause := fmt.Sprintf("(%[1]s.Succeeded || %[1]s.Failed || %[1]s.Errored || %[1]s.Skipped || %[1]s.Omitted)", last)
	gate := workflowapi.DAGTask{
		Name: "cleanup", Template: "echo", Depends: first + " && " + clause,
		Hooks: workflowapi.LifecycleHooks{workflowapi.ExitLifecycleEvent: {Template: "echo"}},
	}
	dag.Tasks = append(dag.Tasks, gate)
	before := w.DeepCopy()
	candidate, err := w.validationCopy()
	require.NoError(t, err)
	require.Equal(t, 3, len(candidate.Spec.Templates), "an exit gate should not force full DAG validation")
	batch := candidate.Spec.Templates[2].DAG.Tasks
	require.Len(t, batch, 1)
	require.Empty(t, batch[0].Depends)
	require.Equal(t, gate.Hooks, batch[0].Hooks)
	require.NoError(t, w.Validate(false, false))
	require.Equal(t, before, w.Workflow)

	// A changed result or a different predecessor in any alternative needs
	// Argo's full expression and ancestry checks.
	for _, custom := range []string{
		strings.Replace(gate.Depends, "stage-0.Failed", "stage-1.Failed", 1),
		strings.Replace(gate.Depends, ".Omitted", ".Unknown", 1),
		first + " && " + last + ".Succeeded",
	} {
		dag.Tasks[len(dag.Tasks)-1].Depends = custom
		require.Nil(t, validationBatches(dag.Tasks))
	}
	dag.Tasks[len(dag.Tasks)-1] = gate
	dag.Tasks[len(dag.Tasks)-1].When = "{{tasks.stage-0.status}} == Succeeded"
	require.Nil(t, validationBatches(dag.Tasks), "keep data references in their original scope")
}
