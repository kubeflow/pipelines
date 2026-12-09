// Copyright 2018 The Kubeflow Authors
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

// Package util
package util

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	stdjson "encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	workflowapi "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	argoclient "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned"
	argoclientwf "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/typed/workflow/v1alpha1"
	argoinformer "github.com/argoproj/argo-workflows/v4/pkg/client/informers/externalversions"
	"github.com/argoproj/argo-workflows/v4/pkg/client/informers/externalversions/workflow/v1alpha1"
	argologging "github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/packer"
	"github.com/argoproj/argo-workflows/v4/workflow/validate"
	"github.com/golang/glog"
	exec "github.com/kubeflow/pipelines/backend/src/common"
	swfregister "github.com/kubeflow/pipelines/backend/src/crd/pkg/apis/scheduledworkflow"
	swfapi "github.com/kubeflow/pipelines/backend/src/crd/pkg/apis/scheduledworkflow/v1beta1"
	"github.com/kubeflow/pipelines/backend/src/driver/driverapi"
	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/json"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/yaml"
)

// Workflow is a type to help manipulate Workflow objects.
type Workflow struct {
	*workflowapi.Workflow
}

var argoContext = argologging.NewSlogLogger(argologging.Info, argologging.Text).NewBackgroundContext()

func NewWorkflowFromBytes(bytes []byte) (*Workflow, error) {
	var workflow workflowapi.Workflow
	err := yaml.Unmarshal(bytes, &workflow)
	if err != nil {
		return nil, NewInvalidInputErrorWithDetails(err, "Failed to unmarshal the inputs")
	}
	return NewWorkflow(&workflow), nil
}

func NewWorkflowFromBytesJSON(bytes []byte) (*Workflow, error) {
	var workflow workflowapi.Workflow
	err := json.Unmarshal(bytes, &workflow)
	if err != nil {
		return nil, NewInvalidInputErrorWithDetails(err, "Failed to unmarshal the inputs")
	}
	return NewWorkflow(&workflow), nil
}

func NewWorkflowFromScheduleWorkflowSpecBytesJSON(bytes []byte) (*Workflow, error) {
	var workflow workflowapi.Workflow
	err := json.Unmarshal(bytes, &workflow)
	if err != nil {
		return nil, NewInvalidInputErrorWithDetails(err, "Failed to unmarshal the inputs into workflow")
	}
	if workflow.Spec.Entrypoint == "" {
		// fall back to unmarshal into  workflow.spec for previously created recurring run.
		err := json.Unmarshal(bytes, &workflow.Spec)
		if err != nil {
			return nil, NewInvalidInputErrorWithDetails(err, "Failed to unmarshal the inputs into workflow.spec")
		}
		workflow.APIVersion = "argoproj.io/v1alpha1"
		workflow.Kind = "Workflow"
	}
	return NewWorkflow(&workflow), nil
}

func NewWorkflowFromInterface(obj interface{}) (*Workflow, error) {
	workflow, ok := obj.(*workflowapi.Workflow)
	if ok {
		return NewWorkflow(workflow), nil
	}
	return nil, NewInvalidInputError("not Workflow struct")
}

// NewWorkflow creates a Workflow.
func NewWorkflow(workflow *workflowapi.Workflow) *Workflow {
	return &Workflow{
		workflow,
	}
}

func UnmarshParametersWorkflow(paramsString string) (SpecParameters, error) {
	if paramsString == "" {
		return nil, nil
	}
	var params []workflowapi.Parameter
	err := json.Unmarshal([]byte(paramsString), &params)
	if err != nil {
		return nil, NewInternalServerError(err, "Parameters have wrong format")
	}
	rev := make(SpecParameters, 0, len(params))
	for _, param := range params {
		rev = append(rev, SpecParameter{
			Name:    param.Name,
			Default: (*string)(param.Default),
			Value:   (*string)(param.Value),
		})
	}
	return rev, nil
}

// MarshalParametersWorkflow marshal parameters to JSON encoded string.
// This also checks result is not longer than a limit.
func MarshalParametersWorkflow(params SpecParameters) (string, error) {
	if params == nil {
		return "[]", nil
	}

	inputParams := make([]workflowapi.Parameter, 0)
	for _, param := range params {
		newParam := workflowapi.Parameter{
			Name:    param.Name,
			Default: ToAnyStringPointer(param.Default),
			Value:   ToAnyStringPointer(param.Value),
		}
		inputParams = append(inputParams, newParam)
	}
	paramBytes, err := json.Marshal(inputParams)
	if err != nil {
		return "", NewInvalidInputErrorWithDetails(err, "Failed to marshal the parameter.")
	}
	if len(paramBytes) > MaxParameterBytes {
		return "", NewInvalidInputError("The input parameter length exceed maximum size of %v.", MaxParameterBytes)
	}
	return string(paramBytes), nil
}

// ExecutionType ArgoWorkflow
func (w *Workflow) ExecutionType() ExecutionType {
	return ArgoWorkflow
}

// ExecutionStatus access status related information
func (w *Workflow) ExecutionStatus() ExecutionStatus {
	return w
}

// NewRetryClaimNonce returns an unpredictable claim secret for RetryClaimNonce.
func NewRetryClaimNonce() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf[:]), nil
}

// RetryPlaceholderClaimValue formats the AnnotationKeyRetryPlaceholderClaim value
// that authenticates a retry placeholder for a run, ClaimRunForRetry generation,
// and unpredictable claim nonce.
func RetryPlaceholderClaimValue(runID string, generation int64, nonce string) string {
	return fmt.Sprintf("%s/%d/%s", runID, generation, nonce)
}

// RetryPlaceholderClaimMatches reports whether objMeta carries a placeholder claim
// for the given run ID, claim generation, and nonce.
func RetryPlaceholderClaimMatches(objMeta *metav1.ObjectMeta, runID string, claimGeneration int64, nonce string) bool {
	if objMeta == nil || runID == "" || claimGeneration <= 0 || nonce == "" {
		return false
	}
	return objMeta.Annotations[AnnotationKeyRetryPlaceholderClaim] == RetryPlaceholderClaimValue(runID, claimGeneration, nonce)
}

// RetryClaimNonceMatches reports whether objMeta carries the stored claim nonce.
func RetryClaimNonceMatches(objMeta *metav1.ObjectMeta, nonce string) bool {
	if objMeta == nil || nonce == "" {
		return false
	}
	return objMeta.Annotations[AnnotationKeyRetryClaimNonce] == nonce
}

// NewRetryPlaceholder creates a suspended Workflow for the first phase of retry recreation.
// The retry-generation claim stays off this object so a create-only partial failure is not
// mistaken for a completed activation when RetryRun re-reads the live Workflow. A dedicated
// placeholder-claim annotation still ties the object to this run, generation, and nonce so
// RetryRun can adopt its UID without trusting a foreign suspended same-name Workflow.
func (w *Workflow) NewRetryPlaceholder() ExecutionSpec {
	placeholder := NewWorkflow(w.DeepCopy())
	placeholder.ClearPersistedNodeStatus()
	placeholder.SetVersion("")
	placeholder.UID = ""
	runID := ""
	if placeholder.Labels != nil {
		runID = placeholder.Labels[LabelKeyWorkflowRunId]
	}
	generationRaw := ""
	nonce := ""
	if placeholder.Annotations != nil {
		generationRaw = placeholder.Annotations[AnnotationKeyRetryGeneration]
		nonce = placeholder.Annotations[AnnotationKeyRetryClaimNonce]
	}
	delete(placeholder.Annotations, AnnotationKeyRetryGeneration)
	if runID != "" && generationRaw != "" && nonce != "" {
		if generation, err := strconv.ParseInt(generationRaw, 10, 64); err == nil && generation > 0 {
			placeholder.SetAnnotations(AnnotationKeyRetryPlaceholderClaim, RetryPlaceholderClaimValue(runID, generation, nonce))
			placeholder.SetAnnotations(AnnotationKeyRetryClaimNonce, nonce)
		}
	}
	suspend := true
	placeholder.Spec.Suspend = &suspend
	return placeholder
}

// SetServiceAccount Set the service account to run the workflow.
func (w *Workflow) SetServiceAccount(serviceAccount string) {
	w.Spec.ServiceAccountName = serviceAccount
}

func (w *Workflow) ServiceAccount() string {
	return w.Spec.ServiceAccountName
}

func (w *Workflow) walkTemplates(visit func(*workflowapi.Template) error) error {
	hasReference := func(ref *workflowapi.TemplateRef, hooks workflowapi.LifecycleHooks) bool {
		if ref != nil {
			return true
		}
		for _, hook := range hooks {
			if hook.TemplateRef != nil {
				return true
			}
		}
		return false
	}
	referenceError := func() error {
		return NewInvalidInputError("external workflow template references cannot be authorized; inline the referenced template")
	}

	var walk func(*workflowapi.Template) error
	walk = func(tmpl *workflowapi.Template) error {
		if tmpl == nil {
			return nil
		}
		if visit != nil {
			if err := visit(tmpl); err != nil {
				return err
			}
		}
		for i := range tmpl.Steps {
			for j := range tmpl.Steps[i].Steps {
				step := &tmpl.Steps[i].Steps[j]
				if hasReference(step.TemplateRef, step.Hooks) {
					return referenceError()
				}
				if err := walk(step.Inline); err != nil {
					return err
				}
			}
		}
		if tmpl.DAG != nil {
			for i := range tmpl.DAG.Tasks {
				task := &tmpl.DAG.Tasks[i]
				if hasReference(task.TemplateRef, task.Hooks) {
					return referenceError()
				}
				if err := walk(task.Inline); err != nil {
					return err
				}
			}
		}
		return nil
	}

	for _, spec := range []*workflowapi.WorkflowSpec{&w.Spec, w.Status.StoredWorkflowSpec} {
		if spec == nil {
			continue
		}
		if spec.WorkflowTemplateRef != nil || hasReference(nil, spec.Hooks) {
			return referenceError()
		}
		if err := walk(spec.TemplateDefaults); err != nil {
			return err
		}
		for i := range spec.Templates {
			if err := walk(&spec.Templates[i]); err != nil {
				return err
			}
		}
	}
	for _, tmpl := range w.Status.StoredTemplates {
		if err := walk(&tmpl); err != nil {
			return err
		}
	}
	return nil
}

// validateNoExternalTemplateReferences rejects template references because KFP
// does not resolve them while validating or authorizing a workflow.
func (w *Workflow) validateNoExternalTemplateReferences() error {
	return w.walkTemplates(nil)
}

// ServiceAccounts returns every service account that pods created by the
// workflow can use.
func (w *Workflow) ServiceAccounts(allowCompilerPodSpecPatch bool) ([]string, error) {
	workflowAccount := w.Spec.ServiceAccountName
	if workflowAccount == "" {
		workflowAccount = "default"
	}
	accounts := make([]string, 0, len(w.Spec.Templates)+1)
	seen := make(map[string]struct{}, len(w.Spec.Templates)+1)
	add := func(account string) {
		if account == workflowServiceAccountTemplate {
			account = workflowAccount
		}
		if account == "" {
			return
		}
		if _, ok := seen[account]; ok {
			return
		}
		seen[account] = struct{}{}
		accounts = append(accounts, account)
	}
	addPatch := func(patch string) error {
		patchAccounts, err := serviceAccountsInPodSpecPatch(patch, allowCompilerPodSpecPatch)
		if err != nil {
			return err
		}
		for _, account := range patchAccounts {
			add(account)
		}
		return nil
	}
	add(workflowAccount)
	if w.Spec.Executor != nil {
		add(w.Spec.Executor.ServiceAccountName)
	}
	for _, plugin := range w.Spec.ExecutorPlugins {
		if plugin.Spec.Sidecar.AutomountServiceAccountToken {
			add(plugin.Name + "-executor-plugin")
		}
	}
	if err := addPatch(w.Spec.PodSpecPatch); err != nil {
		return nil, err
	}

	var artifactGCPatchAccounts []string
	artifactGCPatchInspected := false

	visitArtifacts := func(artifacts []workflowapi.Artifact) error {
		for i := range artifacts {
			artifact := &artifacts[i]
			strategy := w.GetArtifactGCStrategy(artifact)
			if strategy == workflowapi.ArtifactGCNever || strategy == workflowapi.ArtifactGCStrategyUndefined {
				continue
			}
			account := ""
			if w.Spec.ArtifactGC != nil {
				account = w.Spec.ArtifactGC.ServiceAccountName
			}
			if artifact.ArtifactGC != nil && artifact.ArtifactGC.ServiceAccountName != "" {
				account = artifact.ArtifactGC.ServiceAccountName
			}
			if account != "" {
				add(account)
				continue
			}
			if !artifactGCPatchInspected {
				artifactGCPatchInspected = true
				if w.Spec.ArtifactGC != nil {
					var err error
					artifactGCPatchAccounts, err = serviceAccountsInPodSpecPatch(w.Spec.ArtifactGC.PodSpecPatch, allowCompilerPodSpecPatch)
					if err != nil {
						return err
					}
				}
			}
			if len(artifactGCPatchAccounts) == 0 {
				add("default")
			}
			for _, patchAccount := range artifactGCPatchAccounts {
				add(patchAccount)
			}
		}
		return nil
	}

	visitTemplate := func(tmpl *workflowapi.Template) error {
		add(tmpl.ServiceAccountName)
		if tmpl.Executor != nil {
			add(tmpl.Executor.ServiceAccountName)
		}
		if err := addPatch(tmpl.PodSpecPatch); err != nil {
			return err
		}
		return visitArtifacts(tmpl.Outputs.Artifacts)
	}

	if err := w.walkTemplates(visitTemplate); err != nil {
		return nil, err
	}
	// Argo also schedules artifact-GC pods from retained node outputs on retry.
	for _, node := range w.Status.Nodes {
		if node.Type == workflowapi.NodeTypePod && node.Outputs != nil {
			if err := visitArtifacts(node.Outputs.Artifacts); err != nil {
				return nil, err
			}
		}
	}
	if storedSpec := w.Status.StoredWorkflowSpec; storedSpec != nil {
		// Retried workflows retain Argo's cached spec. Inspect its own defaults
		// as well as the submitted spec, including helpers for cached templates.
		storedWorkflow := NewWorkflow(&workflowapi.Workflow{
			Spec: *storedSpec,
			Status: workflowapi.WorkflowStatus{
				StoredTemplates: w.Status.StoredTemplates,
				Nodes:           w.Status.Nodes,
			},
		})
		storedAccounts, err := storedWorkflow.ServiceAccounts(allowCompilerPodSpecPatch)
		if err != nil {
			return nil, err
		}
		for _, account := range storedAccounts {
			add(account)
		}
	}
	return accounts, nil
}

const (
	workflowServiceAccountTemplate        = "{{workflow.serviceAccountName}}"
	podSpecPatchServiceAccountSentinel    = "<unchanged>" // Invalid as a Kubernetes service account name.
	compilerGeneratedPodSpecPatchTemplate = "{{inputs.parameters.pod-spec-patch}}"
)

func serviceAccountsInPodSpecPatch(patch string, allowCompilerPatch bool) ([]string, error) {
	if patch == "" {
		return nil, nil
	}
	if strings.Contains(patch, "{{") {
		if allowCompilerPatch && strings.TrimSpace(patch) == compilerGeneratedPodSpecPatchTemplate {
			return nil, nil
		}
		return nil, NewInvalidInputError("podSpecPatch contains a template expression, so its service account cannot be authorized before execution; use a literal podSpecPatch")
	}

	// Argo preserves JSON input before validating it with encoding/json.
	patchJSON := []byte(patch)
	if !strings.HasPrefix(strings.TrimSpace(patch), "{") {
		var err error
		patchJSON, err = yaml.YAMLToJSON(patchJSON)
		if err != nil {
			return nil, NewInvalidInputError("podSpecPatch is not a valid Kubernetes PodSpec patch; provide a literal valid patch: %v", err)
		}
	}
	// Case variants can be hidden by an inherited canonical field and exposed
	// when a later template patch removes it, before Argo's case-folding decode.
	var fields map[string]stdjson.RawMessage
	if err := stdjson.Unmarshal(patchJSON, &fields); err != nil {
		return nil, NewInvalidInputError("podSpecPatch is not a valid Kubernetes PodSpec patch; provide a literal valid patch: %v", err)
	}
	for field := range fields {
		for _, canonical := range []string{"serviceAccountName", "serviceAccount"} {
			if field != canonical && strings.EqualFold(field, canonical) {
				return nil, NewInvalidInputError("podSpecPatch field %q has a noncanonical service account spelling; use %q", field, canonical)
			}
		}
	}
	if err := stdjson.Unmarshal(patchJSON, &corev1.PodSpec{}); err != nil {
		return nil, NewInvalidInputError("podSpecPatch is not a valid Kubernetes PodSpec patch; provide a literal valid patch: %v", err)
	}
	baseJSON := []byte(`{"serviceAccountName":"` + podSpecPatchServiceAccountSentinel + `"}`)
	patchedJSON, err := strategicpatch.StrategicMergePatch(baseJSON, patchJSON, corev1.PodSpec{})
	if err != nil {
		return nil, NewInvalidInputError("podSpecPatch is not a valid Kubernetes PodSpec patch; provide a literal valid patch: %v", err)
	}
	var patched corev1.PodSpec
	if err := stdjson.Unmarshal(patchedJSON, &patched); err != nil {
		return nil, NewInvalidInputError("podSpecPatch is not a valid Kubernetes PodSpec patch; provide a literal valid patch: %v", err)
	}

	var accounts []string
	canonicalTouched := patched.ServiceAccountName != podSpecPatchServiceAccountSentinel
	if canonicalTouched && patched.ServiceAccountName != "" {
		accounts = append(accounts, patched.ServiceAccountName)
	}
	if patched.DeprecatedServiceAccount != "" {
		accounts = append(accounts, patched.DeprecatedServiceAccount)
	}
	if canonicalTouched && patched.ServiceAccountName == "" && patched.DeprecatedServiceAccount == "" {
		accounts = append(accounts, "default")
	}
	return accounts, nil
}

func (w *Workflow) SpecParameters() SpecParameters {
	rev := make(SpecParameters, 0, len(w.Spec.Arguments.Parameters))
	for _, currentParam := range w.Spec.Arguments.Parameters {
		rev = append(rev, SpecParameter{
			Name:    currentParam.Name,
			Default: (*string)(currentParam.Default),
			Value:   (*string)(currentParam.Value),
		})
	}
	return rev
}

func (w *Workflow) SetSpecParameters(params SpecParameters) {
	desiredSlice := make([]workflowapi.Parameter, 0)
	for _, currentParam := range params {
		newParam := workflowapi.Parameter{
			Name:    currentParam.Name,
			Default: ToAnyStringPointer(currentParam.Default),
			Value:   ToAnyStringPointer(currentParam.Value),
		}
		desiredSlice = append(desiredSlice, newParam)
	}
	w.Spec.Arguments.Parameters = desiredSlice
}

func (w *Workflow) GenerateRetryExecution() (ExecutionSpec, []string, error) {
	switch w.Status.Phase {
	case workflowapi.WorkflowFailed, workflowapi.WorkflowError:
		break
	default:
		return nil, nil, NewBadRequestError(errors.New("workflow cannot be retried"), "Workflow must be Failed/Error to retry")
	}

	newWF := w.DeepCopy()
	// Delete/reset fields which indicate workflow completed
	delete(newWF.Labels, common.LabelKeyCompleted)
	// Delete/reset fields which indicate workflow is finished being persisted to the database
	delete(newWF.Labels, LabelKeyWorkflowPersistedFinalState)
	newWF.Labels[common.LabelKeyPhase] = string(workflowapi.NodeRunning)
	newWF.Status.Phase = workflowapi.WorkflowRunning
	newWF.Status.Conditions.UpsertCondition(workflowapi.Condition{Status: metav1.ConditionFalse, Type: workflowapi.ConditionTypeCompleted})
	newWF.Status.Message = ""
	newWF.Status.FinishedAt = metav1.Time{}
	if newWF.Spec.ActiveDeadlineSeconds != nil && *newWF.Spec.ActiveDeadlineSeconds == 0 {
		// if it was terminated, unset the deadline
		newWF.Spec.ActiveDeadlineSeconds = nil
	}
	// A workflow terminated with a shutdown strategy (e.g. by the persistence
	// agent's image pull failure handling) would otherwise fail again immediately.
	newWF.Spec.Shutdown = ""
	// The image pull failure annotations describe the terminated attempt only;
	// a retry that succeeds must not keep advertising a stale failure.
	delete(newWF.Annotations, AnnotationKeyTerminationReason)
	delete(newWF.Annotations, AnnotationKeyFailedImage)

	// Iterate the previous nodes. If it was successful Pod carry it forward
	newWF.Status.Nodes = make(map[string]workflowapi.NodeStatus)
	onExitNodeName := w.Name + ".onExit"
	var podsToDelete []string
	for _, node := range w.Status.Nodes {
		oldNodeID := RetrievePodName(*w.Workflow, node)
		switch node.Phase {
		case workflowapi.NodeSucceeded, workflowapi.NodeSkipped:
			if !strings.HasPrefix(node.Name, onExitNodeName) {
				newWF.Status.Nodes[node.ID] = node
				continue
			}
		case workflowapi.NodeError, workflowapi.NodeFailed, workflowapi.NodeOmitted:
			if !strings.HasPrefix(node.Name, onExitNodeName) && node.Type == workflowapi.NodeTypeDAG {
				newNode := node.DeepCopy()
				newNode.Phase = workflowapi.NodeRunning
				newNode.Message = ""
				newNode.FinishedAt = metav1.Time{}
				newWF.Status.Nodes[node.ID] = *newNode
				continue
			}
			// do not add this status to the node. pretend as if this node never existed.
		default:
			// Do not allow retry of workflows with pods in Running/Pending phase
			return nil, nil, NewInternalServerError(
				errors.New("workflow cannot be retried"),
				"Workflow cannot be retried with node %s in %s phase", oldNodeID, node.Phase)
		}
		if node.Type == workflowapi.NodeTypePod {
			podsToDelete = append(podsToDelete, oldNodeID)
		}
	}
	for _, node := range newWF.Status.Nodes {
		var children []string
		for _, child := range node.Children {
			if _, ok := newWF.Status.Nodes[child]; ok {
				children = append(children, child)
			}
		}
		var outboundNodes []string
		for _, outboundNode := range node.OutboundNodes {
			if _, ok := newWF.Status.Nodes[outboundNode]; ok {
				outboundNodes = append(outboundNodes, outboundNode)
			}
		}
		node.Children = children
		node.OutboundNodes = outboundNodes
		newWF.Status.Nodes[node.ID] = node
	}
	return NewWorkflow(newWF), podsToDelete, nil
}

func (w *Workflow) Version() string {
	return w.ResourceVersion
}

func (w *Workflow) SetVersion(version string) {
	w.ResourceVersion = version
}

func (w *Workflow) ExecutionName() string {
	return w.Name
}

// SetExecutionName sets the name of a Workflow.
func (w *Workflow) SetExecutionName(name string) {
	w.GenerateName = ""
	w.Name = name
}

func (w *Workflow) ExecutionNamespace() string {
	return w.Namespace
}

func (w *Workflow) SetExecutionNamespace(namespace string) {
	w.Namespace = namespace
}

func (w *Workflow) ExecutionUID() string {
	return string(w.UID)
}

func (w *Workflow) ExecutionObjectMeta() *metav1.ObjectMeta {
	return &w.ObjectMeta
}

func (w *Workflow) ExecutionTypeMeta() *metav1.TypeMeta {
	return &w.TypeMeta
}

func (w *Workflow) IsTerminating() bool {
	return w.Spec.ActiveDeadlineSeconds != nil &&
		*w.Spec.ActiveDeadlineSeconds == 0 &&
		!w.IsInFinalState()
}

// OverrideParameters overrides some of the parameters of a Workflow.
func (w *Workflow) OverrideParameters(desiredParams map[string]string) {
	desiredSlice := make([]workflowapi.Parameter, 0)
	for _, currentParam := range w.Spec.Arguments.Parameters {
		var desiredValue *string = nil
		if param, ok := desiredParams[currentParam.Name]; ok {
			desiredValue = &param
		} else if currentParam.Value != nil {
			desired := currentParam.Value.String()
			desiredValue = &desired
		}

		desiredSlice = append(desiredSlice, workflowapi.Parameter{
			Name:  currentParam.Name,
			Value: ToAnyStringPointer(desiredValue),
		})
	}
	w.Spec.Arguments.Parameters = desiredSlice
}

func (w *Workflow) GetWorkflowParametersAsMap() map[string]string {
	resultAsArray := w.Spec.Arguments.Parameters
	resultAsMap := make(map[string]string)
	for _, param := range resultAsArray {
		if param.Value == nil {
			resultAsMap[param.Name] = ""
		} else {
			resultAsMap[param.Name] = param.Value.String()
		}
	}
	return resultAsMap
}

func (w *Workflow) VerifyParameters(desiredParams map[string]string) error {
	templateParamsMap := make(map[string]*string)
	for _, param := range w.Spec.Arguments.Parameters {
		templateParamsMap[param.Name] = ToStringPointer(param.Value)
	}
	for k := range desiredParams {
		_, ok := templateParamsMap[k]
		if !ok {
			return NewInvalidInputError("Unrecognized input parameter: %v", k)
		}
	}
	return nil
}

// Get converts this object to a workflowapi.Workflow.
func (w *Workflow) Get() *workflowapi.Workflow {
	return w.Workflow
}

func (w *Workflow) ScheduledWorkflowUUIDAsStringOrEmpty() string {
	if w.OwnerReferences == nil {
		return ""
	}

	for _, reference := range w.OwnerReferences {
		if isScheduledWorkflow(reference) {
			return string(reference.UID)
		}
	}

	return ""
}

// RetrievePodName derives the Pod name from a given workflowapi.Workflow and workflowapi.NodeStatus
// This is a workaround for an upstream breaking change with node.ID and node.Name mismatches,
// see https://github.com/argoproj/argo-workflows/issues/10107#issuecomment-1536113642
// This behavior can be reverted by setting POD_NAMES=v1 on the workflow controller
// https://argo-workflows.readthedocs.io/en/release-3.5/upgrading/#e5b131a33-feat-add-template-node-to-pod-name-fixes-1319-6712
func RetrievePodName(wf workflowapi.Workflow, node workflowapi.NodeStatus) string {
	if wf.APIVersion == "v1" || wf.Annotations["workflows.argoproj.io/pod-name-format"] == "v1" {
		return node.ID
	}
	if wf.Name == node.Name {
		return wf.Name
	}

	split := strings.Split(node.ID, "-")
	hash := split[len(split)-1]

	prefix := wf.Name
	if !strings.Contains(node.Name, ".inline") {
		prefix = fmt.Sprintf("%s-%s", wf.Name, node.TemplateName)
	}

	return fmt.Sprintf("%s-%s", prefix, hash)
}

func containsScheduledWorkflow(references []metav1.OwnerReference) bool {
	if references == nil {
		return false
	}

	for _, reference := range references {
		if isScheduledWorkflow(reference) {
			return true
		}
	}

	return false
}

func isScheduledWorkflow(reference metav1.OwnerReference) bool {
	gvk := schema.GroupVersionKind{
		Group:   swfapi.SchemeGroupVersion.Group,
		Version: swfapi.SchemeGroupVersion.Version,
		Kind:    swfregister.Kind,
	}

	if reference.APIVersion == gvk.GroupVersion().String() &&
		reference.Kind == gvk.Kind &&
		reference.UID != "" {
		return true
	}
	return false
}

func (w *Workflow) ScheduledAtInSecOr0() int64 {
	if w.Labels == nil {
		return 0
	}

	for key, value := range w.Labels {
		if key == LabelKeyWorkflowEpoch {
			result, err := RetrieveInt64FromLabel(value)
			if err != nil {
				glog.Errorf("Could not retrieve scheduled epoch from label key (%v) and label value (%v).", key, value)
				return 0
			}
			return result
		}
	}

	return 0
}

func (w *Workflow) FinishedAt() int64 {
	if w.Status.FinishedAt.IsZero() {
		// If workflow is not finished
		return 0
	}
	return w.Status.FinishedAt.Unix()
}

func (w *Workflow) Condition() exec.ExecutionPhase {
	return exec.ExecutionPhase(w.Status.Phase)
}

func (w *Workflow) Message() string {
	return w.Status.Message
}

func (w *Workflow) FinishedAtTime() metav1.Time {
	return w.Status.FinishedAt
}

func (w *Workflow) StartedAtTime() metav1.Time {
	return w.Status.StartedAt
}

const (
	metricsArtifactName = "mlpipeline-metrics"
)

func (w *Workflow) ToStringForStore() string {
	workflow, err := json.Marshal(w.Workflow)
	if err != nil {
		glog.Errorf("Could not marshal the workflow: %v", w.Workflow)
		return ""
	}
	return string(workflow)
}

func (w *Workflow) HasScheduledWorkflowAsParent() bool {
	return containsScheduledWorkflow(w.Workflow.OwnerReferences)
}

func (w *Workflow) GetExecutionSpec() ExecutionSpec {
	workflow := w.DeepCopy()
	workflow.Status = workflowapi.WorkflowStatus{}
	workflow.TypeMeta = metav1.TypeMeta{Kind: w.Kind, APIVersion: w.APIVersion}
	// To prevent collisions, clear name, set GenerateName to first 200 runes of previous name.
	nameRunes := []rune(w.Name)
	length := len(nameRunes)
	if length > 200 {
		length = 200
	}
	workflow.ObjectMeta = metav1.ObjectMeta{GenerateName: string(nameRunes[:length])}
	return NewWorkflow(workflow)
}

// SetAnnotationsToAllTemplatesIfKeyNotExist sets annotations on all templates in a Workflow
// if the annotation key does not exist
func (w *Workflow) SetAnnotationsToAllTemplatesIfKeyNotExist(key string, value string) {
	if len(w.Spec.Templates) == 0 {
		return
	}
	for index := range w.Spec.Templates {
		if w.Spec.Templates[index].Metadata.Annotations == nil {
			w.Spec.Templates[index].Metadata.Annotations = make(map[string]string)
		}
		if _, isSet := w.Spec.Templates[index].Metadata.Annotations[key]; isSet {
			continue
		}
		w.Spec.Templates[index].Metadata.Annotations[key] = value
	}
}

// SetLabels sets labels on all templates in a Workflow
func (w *Workflow) SetLabelsToAllTemplates(key string, value string) {
	if len(w.Spec.Templates) == 0 {
		return
	}
	for index := range w.Spec.Templates {
		if w.Spec.Templates[index].Metadata.Labels == nil {
			w.Spec.Templates[index].Metadata.Labels = make(map[string]string)
		}
		if w.Spec.Templates[index].Metadata.Labels[key] != value {
			w.Spec.Templates[index].Metadata.Labels[key] = value
		}
	}
}

// UpsertRuntimeConfig adds or replaces runtime config for the specified
// runtime roles. Container templates receive it as env vars using the
// AnnotationKeyRuntimeRole annotation stamped by the compiler.
// Driver runtime config is passed through executor plugin args because Argo
// executor plugins do not expose a pod container env block here.
func (w *Workflow) UpsertRuntimeConfig(runtimeConfig map[string]string, roles ...ExecutionRuntimeRole) error {
	if len(runtimeConfig) == 0 || len(w.Spec.Templates) == 0 {
		return nil
	}
	envList := make([]corev1.EnvVar, 0, len(runtimeConfig))
	for k, v := range runtimeConfig {
		envList = append(envList, corev1.EnvVar{Name: k, Value: v})
	}
	if err := w.UpsertRuntimeEnvVars(envList, roles...); err != nil {
		return err
	}
	if !slices.Contains(roles, ExecutionRuntimeRoleDriver) {
		return nil
	}
	for i := range w.Spec.Templates {
		tmpl := &w.Spec.Templates[i]
		if tmpl.Plugin != nil {
			if err := upsertRuntimeArgs(tmpl, runtimeConfig); err != nil {
				return err
			}
		}
	}
	return nil
}

// UpsertRuntimeEnvVars adds or replaces env vars on workflow containers
// matching the specified runtime roles using the AnnotationKeyRuntimeRole
// annotation stamped by the compiler. Templates without the annotation are
// skipped.
func (w *Workflow) UpsertRuntimeEnvVars(envVars []corev1.EnvVar, roles ...ExecutionRuntimeRole) error {
	if len(envVars) == 0 || len(w.Spec.Templates) == 0 {
		return nil
	}
	roleSet := make(map[ExecutionRuntimeRole]bool, len(roles))
	for _, r := range roles {
		roleSet[r] = true
	}
	for i := range w.Spec.Templates {
		tmpl := &w.Spec.Templates[i]
		if tmpl.Container == nil {
			continue
		}
		role := tmpl.Metadata.Annotations[AnnotationKeyRuntimeRole]
		if role == "" || !roleSet[ExecutionRuntimeRole(role)] {
			continue
		}
		tmpl.Container.Env = upsertEnvVars(tmpl.Container.Env, envVars)
	}
	return nil
}

func upsertRuntimeArgs(tmpl *workflowapi.Template, runtimeArgs map[string]string) error {
	plugin, owned, err := driverapi.DecodePluginConfig(tmpl.Plugin.Value)
	if err != nil {
		return fmt.Errorf("template %q: %w", tmpl.Name, err)
	}
	if !owned {
		return nil
	}
	existingRuntimeArgs := make(map[string]string)
	if existing, ok := plugin.Args["runtime_args"].(string); ok && existing != "" {
		if err := stdjson.Unmarshal([]byte(existing), &existingRuntimeArgs); err != nil {
			return fmt.Errorf("template %q has invalid runtime_args; recompile the pipeline: %w", tmpl.Name, err)
		}
	}
	if existingRuntimeArgs == nil { // a JSON "null" string unmarshals to a nil map
		existingRuntimeArgs = make(map[string]string)
	}
	for key, value := range runtimeArgs {
		existingRuntimeArgs[key] = value
	}
	runtimeArgsValue, err := stdjson.Marshal(existingRuntimeArgs)
	if err != nil {
		return fmt.Errorf("failed to marshal runtime args for template %q: %w", tmpl.Name, err)
	}
	plugin.Args["runtime_args"] = string(runtimeArgsValue)
	// An Argo template carries exactly one plugin, so re-encoding only ours is lossless.
	value, err := driverapi.EncodePluginValue(plugin.Args)
	if err != nil {
		return fmt.Errorf("template %q: %w", tmpl.Name, err)
	}
	tmpl.Plugin.Value = value
	return nil
}

// upsertEnvVars merges toAdd into existing: env vars whose name already
// exists are replaced; new names are appended.
func upsertEnvVars(existing []corev1.EnvVar, toAdd []corev1.EnvVar) []corev1.EnvVar {
	nameIndex := make(map[string]int, len(existing))
	for i, e := range existing {
		nameIndex[e.Name] = i
	}
	for _, e := range toAdd {
		if idx, ok := nameIndex[e.Name]; ok {
			existing[idx] = e
		} else {
			nameIndex[e.Name] = len(existing)
			existing = append(existing, e)
		}
	}
	return existing
}

// SetOwnerReferences sets owner references on a Workflow.
func (w *Workflow) SetOwnerReferences(schedule *swfapi.ScheduledWorkflow) {
	w.OwnerReferences = []metav1.OwnerReference{
		*metav1.NewControllerRef(schedule, schema.GroupVersionKind{
			Group:   swfapi.SchemeGroupVersion.Group,
			Version: swfapi.SchemeGroupVersion.Version,
			Kind:    swfregister.Kind,
		}),
	}
}

func (w *Workflow) SetLabels(key string, value string) {
	if w.Labels == nil {
		w.Labels = make(map[string]string)
	}
	w.Labels[key] = value
}

func (w *Workflow) SetAnnotations(key string, value string) {
	if w.Annotations == nil {
		w.Annotations = make(map[string]string)
	}
	w.Annotations[key] = value
}

func (w *Workflow) SetPodMetadataLabels(key string, value string) {
	if w.Workflow.Spec.PodMetadata == nil {
		w.Workflow.Spec.PodMetadata = &workflowapi.Metadata{}
	}
	if w.Workflow.Spec.PodMetadata.Labels == nil {
		w.Workflow.Spec.PodMetadata.Labels = make(map[string]string)
	}
	w.Workflow.Spec.PodMetadata.Labels[key] = value
}

func (w *Workflow) ReplaceUID(id string) error {
	newWorkflowString := strings.ReplaceAll(w.ToStringForStore(), "{{workflow.uid}}", id)
	var workflow *workflowapi.Workflow
	if err := json.Unmarshal([]byte(newWorkflowString), &workflow); err != nil {
		return NewInternalServerError(err,
			"Failed to unmarshal workflow spec manifest. Workflow: %s", w.ToStringForStore())
	}
	w.Workflow = workflow
	return nil
}

func (w *Workflow) SetCannonicalLabels(name string, nextScheduledEpoch int64, index int64) {
	w.SetLabels(LabelKeyWorkflowScheduledWorkflowName, name)
	w.SetLabels(LabelKeyWorkflowEpoch, FormatInt64ForLabel(nextScheduledEpoch))
	w.SetLabels(LabelKeyWorkflowIndex, FormatInt64ForLabel(index))
	w.SetLabels(LabelKeyWorkflowIsOwnedByScheduledWorkflow, "true")
}

// FindObjectStoreArtifactKeyOrEmpty looks up the first S3 artifact with the specified artifactName
// on the specified node ID or derived Pod name. If the node has no outputs (e.g., a retry parent or step group node),
// it recursively checks the node's children up to a bounded depth. This handles the hierarchy
// introduced by templateDefaults.retryStrategy: StepGroup → Retry → Pod.
// Returns empty string if nothing is found.
func (w *Workflow) FindObjectStoreArtifactKeyOrEmpty(nodeName string, artifactName string) string {
	if w.Status.Nodes == nil {
		return ""
	}
	node, found := w.Status.Nodes[nodeName]
	if !found {
		for _, candidate := range w.Status.Nodes {
			if RetrievePodName(*w.Workflow, candidate) == nodeName {
				node = candidate
				found = true
				break
			}
		}
	}
	if !found {
		return ""
	}
	// maxDepth of 3 covers: StepGroup → Retry → Pod (deepest expected path).
	return w.findArtifactKeyRecursive(node, artifactName, 3)
}

// findArtifactKeyRecursive searches the node and its children (up to maxDepth levels)
// for an S3 artifact with the given name.
func (w *Workflow) findArtifactKeyRecursive(node workflowapi.NodeStatus, artifactName string, maxDepth int) string {
	if s3Key := findArtifactS3KeyFromNode(node, artifactName); s3Key != "" {
		return s3Key
	}
	if maxDepth <= 0 {
		return ""
	}
	for _, childNodeID := range node.Children {
		if childNode, childFound := w.Status.Nodes[childNodeID]; childFound {
			if s3Key := w.findArtifactKeyRecursive(childNode, artifactName, maxDepth-1); s3Key != "" {
				return s3Key
			}
		}
	}
	return ""
}

// findArtifactS3KeyFromNode extracts the S3 key for a named artifact from a node's outputs.
func findArtifactS3KeyFromNode(node workflowapi.NodeStatus, artifactName string) string {
	if node.Outputs == nil || node.Outputs.Artifacts == nil {
		return ""
	}
	for _, artifact := range node.Outputs.Artifacts {
		if artifact.Name == artifactName && artifact.S3 != nil && artifact.S3.Key != "" {
			return artifact.S3.Key
		}
	}
	return ""
}

// IsInFinalState whether the workflow is in a final state.
func (w *Workflow) IsInFinalState() bool {
	// Workflows in the statuses other than pending or running are considered final.
	if w.Status.Phase == workflowapi.WorkflowSucceeded || w.Status.Phase == workflowapi.WorkflowFailed || w.Status.Phase == workflowapi.WorkflowError {
		return true
	}
	return false
}

// PersistedFinalState whether the workflow final state has being persisted.
func (w *Workflow) PersistedFinalState() bool {
	if _, ok := w.GetLabels()[LabelKeyWorkflowPersistedFinalState]; ok {
		// If the label exist, workflow final state has being persisted.
		return true
	}
	return false
}

func (w *Workflow) Validate(lint, ignoreEntrypoint bool) error {
	// Argo validation receives no external-template getters, so reject
	// references instead of allowing validation to dereference a nil getter.
	if err := w.validateNoExternalTemplateReferences(); err != nil {
		return err
	}
	err := validate.Workflow(ArgoContext(), nil, nil, w.Workflow, nil, validate.Opts{
		Lint:                       lint,
		IgnoreEntrypoint:           ignoreEntrypoint,
		WorkflowTemplateValidation: false, // not used by kubeflow
	})

	return err
}

func (w *Workflow) Decompress() error {
	return packer.DecompressWorkflow(ArgoContext(), w.Workflow)
}

func ArgoContext() context.Context {
	return argoContext
}

func (w *Workflow) CanRetry() error {
	if w == nil || w.Workflow == nil {
		return NewInvalidInputError("Cannot retry an empty workflow; create a new run from pipeline IR")
	}
	if w.Workflow.Status.OffloadNodeStatusVersion != "" {
		return NewBadRequestError(
			errors.New("workflow cannot be retried"),
			"Cannot retry workflow with offloaded node status. Hydrate node statuses from Argo offload storage, or clone the run instead of retrying",
		)
	}
	// The IR compiler emits this format marker. It is not an authorization boundary.
	metadata := w.Spec.PodMetadata
	if metadata == nil || (metadata.Labels[V2ComponentKey] != "true" && metadata.Annotations[V2ComponentKey] != "true") {
		return NewInvalidInputError("Cannot retry workflow missing the IR compiler's v2_component pod metadata marker; create a new run from pipeline IR and ensure controllers and webhooks preserve spec.podMetadata")
	}
	return nil
}

// TODO: merge with ToStringForStore()
func (w *Workflow) ToStringForSchedule() string {
	workflow, err := json.Marshal(w.Workflow)
	if err != nil {
		glog.Errorf("Could not marshal the workflow: %v", w.Workflow)
		return ""
	}
	return string(workflow)
}

func (w *Workflow) NodeStatuses() map[string]NodeStatus {
	rev := make(map[string]NodeStatus, len(w.Status.Nodes))
	for id, node := range w.Status.Nodes {
		rev[id] = NodeStatus{
			ID:          RetrievePodName(*w.Workflow, node),
			DisplayName: node.DisplayName,
			Type:        string(node.Type),
			State:       string(node.Phase),
			StartTime:   node.StartedAt.Unix(),
			CreateTime:  node.StartedAt.Unix(),
			FinishTime:  node.FinishedAt.Unix(),
			Children:    node.Children,
			Message:     node.Message,
			BoundaryID:  node.BoundaryID,
		}
	}
	return rev
}

func (w *Workflow) HasNodes() bool {
	return len(w.Status.Nodes) > 0
}

// implementation of ExecutionClientInterface
type WorkflowClient struct {
	client *argoclient.Clientset
}

func (wc *WorkflowClient) Execution(namespace string) ExecutionInterface {
	var informer v1alpha1.WorkflowInformer
	if namespace == "" {
		informer = argoinformer.NewSharedInformerFactory(wc.client, time.Second*30).
			Argoproj().V1alpha1().Workflows()
	} else {
		informer = argoinformer.NewFilteredSharedInformerFactory(wc.client, time.Second*30, namespace, nil).
			Argoproj().V1alpha1().Workflows()
	}

	return &WorkflowInterface{
		workflowInterface: wc.client.ArgoprojV1alpha1().Workflows(namespace),
		informer:          informer,
	}
}

func (wc *WorkflowClient) Compare(old, new interface{}) bool {
	newWorkflow := new.(*workflowapi.Workflow)
	oldWorkflow := old.(*workflowapi.Workflow)
	// Periodic resync will send update events for all known Workflows.
	// Two different versions of the same WorkflowHistory will always have different RVs.
	return newWorkflow.ResourceVersion != oldWorkflow.ResourceVersion
}

type WorkflowInterface struct {
	workflowInterface argoclientwf.WorkflowInterface
	informer          v1alpha1.WorkflowInformer
}

func (wfi *WorkflowInterface) Create(ctx context.Context, execution ExecutionSpec, opts metav1.CreateOptions) (ExecutionSpec, error) {
	workflow, ok := execution.(*Workflow)
	if !ok {
		return nil, fmt.Errorf("execution is not a valid ExecutionSpec for Argo Workflow")
	}

	revWorkflow, err := wfi.workflowInterface.Create(ctx, workflow.Workflow, opts)
	if err != nil {
		return nil, err
	}
	return &Workflow{Workflow: revWorkflow}, nil
}

func (wfi *WorkflowInterface) Update(ctx context.Context, execution ExecutionSpec, opts metav1.UpdateOptions) (ExecutionSpec, error) {
	workflow, ok := execution.(*Workflow)
	if !ok {
		return nil, fmt.Errorf("execution is not a valid ExecutionSpec for Argo Workflow")
	}

	revWorkflow, err := wfi.workflowInterface.Update(ctx, workflow.Workflow, opts)
	if err != nil {
		return nil, err
	}
	return &Workflow{Workflow: revWorkflow}, nil
}

func (wfi *WorkflowInterface) Delete(ctx context.Context, name string, opts metav1.DeleteOptions) error {
	return wfi.workflowInterface.Delete(ctx, name, opts)
}

func (wfi *WorkflowInterface) DeleteCollection(ctx context.Context, opts metav1.DeleteOptions, listOpts metav1.ListOptions) error {
	return wfi.workflowInterface.DeleteCollection(ctx, opts, listOpts)
}

func (wfi *WorkflowInterface) Get(ctx context.Context, name string, opts metav1.GetOptions) (ExecutionSpec, error) {
	revWorkflow, err := wfi.workflowInterface.Get(ctx, name, opts)
	if err != nil {
		return nil, err
	}
	return &Workflow{Workflow: revWorkflow}, nil
}

func (wfi *WorkflowInterface) List(ctx context.Context, opts metav1.ListOptions) (*ExecutionSpecList, error) {
	wlist, err := wfi.workflowInterface.List(ctx, opts)
	if err != nil {
		return nil, err
	}

	rev := make(ExecutionSpecList, 0, len(wlist.Items))
	for _, wf := range wlist.Items {
		rev = append(rev, &Workflow{Workflow: &wf})
	}
	return &rev, nil
}

func (wfi *WorkflowInterface) Patch(ctx context.Context, name string, pt types.PatchType, data []byte, opts metav1.PatchOptions, subresources ...string) (ExecutionSpec, error) {
	revWorkflow, err := wfi.workflowInterface.Patch(ctx, name, pt, data, opts, subresources...)
	if err != nil {
		return nil, err
	}
	return &Workflow{Workflow: revWorkflow}, nil
}

type WorkflowInformer struct {
	informer v1alpha1.WorkflowInformer
	factory  argoinformer.SharedInformerFactory
}

func (wfi *WorkflowInformer) AddEventHandler(funcs cache.ResourceEventHandler) (cache.ResourceEventHandlerRegistration, error) {
	return wfi.informer.Informer().AddEventHandler(funcs)
}

func (wfi *WorkflowInformer) HasSynced() func() bool {
	return wfi.informer.Informer().HasSynced
}

func (wfi *WorkflowInformer) Get(namespace string, name string) (ExecutionSpec, bool, error) {
	workflow, err := wfi.informer.Lister().Workflows(namespace).Get(name)
	if err != nil {
		return nil, IsNotFound(err), errors.Wrapf(err,
			"Error retrieving workflow (%v) in namespace (%v): %v", name, namespace, err)
	}
	return NewWorkflow(workflow), false, nil
}

func (wfi *WorkflowInformer) List(namespace string, labels *labels.Selector) (ExecutionSpecList, error) {
	workflows, err := wfi.informer.Lister().Workflows(namespace).List(*labels)
	if err != nil {
		return nil, err
	}

	rev := make(ExecutionSpecList, 0, len(workflows))
	for _, workflow := range workflows {
		rev = append(rev, NewWorkflow(workflow))
	}
	return rev, nil
}

func (wfi *WorkflowInformer) InformerFactoryStart(stopCh <-chan struct{}) {
	wfi.factory.Start(stopCh)
}
