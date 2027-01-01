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
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	workflowapi "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/sorting"
	argotemplate "github.com/argoproj/argo-workflows/v4/util/template"
	"k8s.io/apimachinery/pkg/util/intstr"
)

const (
	// Small scopes also keep repeated calls to a shared DAG inexpensive.
	validationBatchSize   = 8
	validationBatchPrefix = "kfp-validation-batch-"
)

// Avoid repeatedly substituting literal compiler payloads for each call.
// Preserve references even inside JSON strings. Argo resolves those again
// when validating the submitted workflow.
func maskCompilerArguments(parameters []workflowapi.Parameter) {
	for i := range parameters {
		param := &parameters[i]
		if param.Value == nil || param.ValueFrom != nil || param.Enum != nil {
			continue
		}
		value := param.Value.String()
		if strings.Contains(value, "{{") {
			continue
		}
		switch {
		case param.Name == "runtime-config", strings.HasPrefix(param.Name, "kubernetes-"), strings.HasPrefix(param.Name, "implementations-"):
			if strings.HasPrefix(value, "{") {
				*param.Value = "{}"
			}
		case strings.HasPrefix(param.Name, "pod-metadata-"):
			// Give literal metadata keys distinct values during substitution.
			*param.Value = workflowapi.AnyString(param.Name)
		}
	}
}

func literalPodMetadata(metadata workflowapi.Metadata) bool {
	for _, fields := range []map[string]string{metadata.Labels, metadata.Annotations} {
		for key, value := range fields {
			if strings.ContainsAny(key, "{}") || strings.ContainsAny(value, "{}") {
				return false
			}
		}
	}
	return true
}

// Keep validation changes isolated from the workflow used for authorization and execution.
func (w *Workflow) validationCopy() (*workflowapi.Workflow, error) {
	candidate := NewWorkflow(w.DeepCopy())
	maskCompilerArguments(candidate.Spec.Arguments.Parameters)

	// Reserve unresolved call targets too. A validation-only template must
	// never make a missing reference valid.
	names := map[string]bool{candidate.Spec.Entrypoint: true}
	reserve := func(name string, hooks workflowapi.LifecycleHooks) {
		names[name] = true
		for _, hook := range hooks {
			names[hook.Template] = true
		}
	}
	reserve(candidate.Spec.OnExit, candidate.Spec.Hooks)
	hasGlobalOutputs := false
	dynamicTimeout := false
	pods := candidate.Spec.PodMetadata
	canOmitPodMetadata := candidate.Spec.TemplateDefaults == nil && (pods == nil || literalPodMetadata(*pods))
	if err := candidate.walkTemplates(func(tmpl *workflowapi.Template) error {
		dynamicTimeout = dynamicTimeout || strings.Contains(tmpl.Timeout, "{{")
		// The generic inert expression marker is not a valid integer. Use
		// a positive stand-in for a single expression in this typed field.
		if deadline := tmpl.ActiveDeadlineSeconds; deadline != nil {
			expr, opened := strings.CutPrefix(deadline.StrVal, "{{=")
			expr, closed := strings.CutSuffix(expr, "}}")
			if opened && closed && expr != "" && !strings.Contains(expr, "{{") && !strings.Contains(expr, "}}") {
				placeholder := intstr.FromInt32(1)
				tmpl.ActiveDeadlineSeconds = &placeholder
			}
		}
		canOmitPodMetadata = canOmitPodMetadata && literalPodMetadata(tmpl.Metadata)
		names[tmpl.Name] = true
		for _, param := range tmpl.Outputs.Parameters {
			hasGlobalOutputs = hasGlobalOutputs || param.GlobalName != ""
		}
		for _, artifact := range tmpl.Outputs.Artifacts {
			hasGlobalOutputs = hasGlobalOutputs || artifact.GlobalName != ""
		}
		if tmpl.DAG != nil {
			for i := range tmpl.DAG.Tasks {
				task := &tmpl.DAG.Tasks[i]
				reserve(task.Template, task.Hooks)
				maskCompilerArguments(task.Arguments.Parameters)
			}
		}
		for _, group := range tmpl.Steps {
			for i := range group.Steps {
				step := &group.Steps[i]
				reserve(step.Template, step.Hooks)
				maskCompilerArguments(step.Arguments.Parameters)
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}

	// Argo merges and substitutes pod metadata on every template lookup.
	// Literal pod fields define no workflow variables. Keep both levels
	// together if either has references, since local keys override global ones.
	if canOmitPodMetadata {
		candidate.Spec.PodMetadata = nil
		for i := range candidate.Spec.Templates {
			candidate.Spec.Templates[i].Metadata = workflowapi.Metadata{}
		}
	}

	// The compiler only generates simple references. Disable expression
	// evaluation throughout the validation copy, including raw plugin JSON.
	manifest, err := json.Marshal(candidate.Workflow)
	if err != nil {
		return nil, fmt.Errorf("marshal workflow for validation: %w", err)
	}
	opener := []byte("{{=")
	if bytes.Contains(manifest, opener) {
		var inert workflowapi.Workflow
		if err := json.Unmarshal(bytes.ReplaceAll(manifest, opener, []byte("[[=")), &inert); err != nil {
			return nil, fmt.Errorf("decode workflow for validation: %w", err)
		}
		candidate = NewWorkflow(&inert)
	}
	// Global outputs make the order of template validation significant.
	// Detached batches receive fake arguments. Keep the caller's input
	// scope when a timeout depends on substitution. KFP's generated DAGs
	// take a parent task ID but do not parameterize timeouts.
	if !hasGlobalOutputs && !dynamicTimeout {
		batchValidationDAGs(&candidate.Spec, names)
	}
	return candidate.Workflow, nil
}

// Argo copies the scope of an entire DAG for every task and repeatedly walks
// and sorts all ancestors. Validate the full ordering graph once, then let
// Argo check every call and its data dependencies in small, independent DAGs.
// Argo validates every local template, including ones outside the entrypoint.
func batchValidationDAGs(spec *workflowapi.WorkflowSpec, names map[string]bool) {
	// Argo makes workflow.failures available only after the entrypoint.
	// Moving a main task into a later group could make an invalid read pass.
	if spec.OnExit != "" {
		return
	}
	for name := range names {
		if strings.Contains(name, "{{") {
			return
		}
	}
	for _, param := range spec.Arguments.Parameters {
		if param.Value != nil && strings.Contains(param.Value.String(), "{{") {
			// Substitution could introduce a reference that is not in the task.
			return
		}
	}
	nextID := len(spec.Templates)
	for i := range spec.Templates {
		tmpl := &spec.Templates[i]
		if tmpl.DAG == nil || len(tmpl.DAG.Tasks) <= validationBatchSize || tmpl.DAG.Target != "" ||
			tmpl.HasOutputs() || tmpl.Name == spec.Entrypoint && tmpl.Inputs.HasInputs() {
			continue
		}
		batches := validationBatches(tmpl.DAG.Tasks)
		if len(batches) < 2 {
			continue
		}
		tmpl.DAG.Tasks = batches[0]
		for _, batch := range batches[1:] {
			// Keep the same input scope, including retry variables.
			extra, dag := *tmpl, *tmpl.DAG
			for {
				extra.Name = validationBatchPrefix + strconv.Itoa(nextID)
				nextID++
				if !names[extra.Name] {
					break
				}
			}
			dag.Tasks = batch
			extra.DAG = &dag
			spec.Templates = append(spec.Templates, extra)
		}
	}
}

// A task name cannot begin with a digit in a DAG using enhanced depends.
var validationTaskName = regexp.MustCompile(`^[A-Za-z][-A-Za-z0-9]*$`)

// TaskFinalStateDependency returns the Argo clause used by KFP exit gates.
// Keep generation and validation in sync so a clause represents exactly one edge.
func TaskFinalStateDependency(name string) string {
	return fmt.Sprintf("(%[1]s.Succeeded || %[1]s.Failed || %[1]s.Errored || %[1]s.Skipped || %[1]s.Omitted)", name)
}

// Only recognize the exact conjunctions generated by KFP for ordinary tasks
// and exit gates. Other dependency expressions need Argo's full DAG validation.
func validationNode(task *workflowapi.DAGTask) *sorting.TopologicalSortingNode {
	if !validationTaskName.MatchString(task.Name) || len(task.Dependencies) > 0 ||
		task.ContinueOn != nil || task.Inline != nil {
		return nil
	}
	node := &sorting.TopologicalSortingNode{NodeName: task.Name}
	if task.Depends == "" {
		return node
	}
	exitGate := task.HasExitHook() && strings.HasPrefix(task.Depends, "(")
	for term := range strings.SplitSeq(task.Depends, " && ") {
		var name string
		if exitGate {
			// All five alternatives must name the same predecessor.
			name, _, _ = strings.Cut(strings.TrimPrefix(term, "("), ".")
			if term != TaskFinalStateDependency(name) {
				return nil
			}
		} else {
			var ok bool
			name, ok = strings.CutSuffix(term, ".Succeeded")
			if !ok {
				return nil
			}
		}
		if !validationTaskName.MatchString(name) {
			return nil
		}
		node.Dependencies = append(node.Dependencies, name)
	}
	return node
}

// Check the whole call, including conditions, iteration and hook arguments.
// KFP readers get their data from the immediately preceding driver. A more
// general reference needs the original DAG's full ancestry and scope.
func readsPreviousTask(task *workflowapi.DAGTask, previous string) (bool, error) {
	raw, err := json.Marshal(task)
	if err != nil {
		return false, err
	}
	reads := false
	err = argotemplate.Validate(string(raw), func(tag string) error {
		path, ok := strings.CutPrefix(strings.TrimSpace(tag), "tasks.")
		if !ok {
			return nil
		}
		if previous == "" || task.Depends != previous+".Succeeded" || !strings.HasPrefix(path, previous+".") {
			return fmt.Errorf("nonlocal task reference")
		}
		reads = true
		return nil
	})
	return reads, err
}

func validationBatches(tasks []workflowapi.DAGTask) [][]workflowapi.DAGTask {
	graph := make([]*sorting.TopologicalSortingNode, len(tasks))
	var batches [][]workflowapi.DAGTask
	batch := make([]workflowapi.DAGTask, 0, validationBatchSize+1)
	previous := ""
	for i, task := range tasks {
		graph[i] = validationNode(&task)
		if graph[i] == nil {
			return nil
		}
		reads, err := readsPreviousTask(&task, previous)
		if err != nil {
			return nil
		}
		if !reads {
			// Ordering edges are checked on the full graph below. Never
			// separate a reader from its driver or remove its dependency.
			task.Depends = ""
			if len(batch) >= validationBatchSize {
				batches = append(batches, batch)
				batch = make([]workflowapi.DAGTask, 0, validationBatchSize+1)
			}
		}
		batch = append(batch, task)
		previous = task.Name
	}
	// The same sorter runs first in Argo. Leave malformed graphs intact so
	// that it reports the original error, including the template path.
	if _, err := sorting.TopologicalSorting(graph); err != nil {
		return nil
	}
	return append(batches, batch)
}
