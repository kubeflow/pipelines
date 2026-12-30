// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package coordinator

import (
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/v2/compiler"
	"github.com/kubeflow/pipelines/backend/src/v2/driver"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

// rootScope is the scope path of the pipeline's root DAG.
const rootScope = "root"

// plan is a run's pipeline, checked to be executable by this runtime.
type plan struct {
	spec       *pipelinespec.PipelineSpec
	specStruct *structpb.Struct
	deployment *pipelinespec.PipelineDeploymentConfig
}

// executorOf returns a component's executor, or nil for a DAG.
func (p *plan) executorOf(component *pipelinespec.ComponentSpec) *pipelinespec.PipelineDeploymentConfig_ExecutorSpec {
	return p.deployment.GetExecutors()[component.GetExecutorLabel()]
}

// unsupported is a feature the runtime cannot execute. The run is rejected
// before any task starts.
type unsupported struct {
	task    string
	feature string
	// byExecutor means another executor of this runtime could run the task.
	byExecutor bool
}

func (u unsupported) String() string {
	return fmt.Sprintf("task %q uses %s", u.task, u.feature)
}

// Validate reports why the runtime cannot execute the job, or nil. The API
// server calls it at submission.
//
// platform may be nil; it is only known at submission, because the job does not
// carry it. capabilities are the executor's.
func Validate(job *pipelinespec.PipelineJob, platform *pipelinespec.PlatformSpec, capabilities runtime.ExecutorCapabilities) error {
	_, err := newPlan(job, platform, capabilities)
	return err
}

// newPlan checks every task, including ones a run may never reach, and reports
// all unsupported features together.
func newPlan(job *pipelinespec.PipelineJob, platform *pipelinespec.PlatformSpec, capabilities runtime.ExecutorCapabilities) (*plan, error) {
	specStruct := job.GetPipelineSpec()
	// A spec submitted with a platform spec nests the pipeline spec.
	if nested, ok := specStruct.GetFields()["pipeline_spec"]; ok {
		specStruct = nested.GetStructValue()
	}
	scope, err := util.NewScopePathFromStruct(specStruct)
	if err != nil {
		return nil, fmt.Errorf("the run's pipeline spec is unreadable: %w", err)
	}
	spec := scope.GetPipelineSpec()

	deployment := &pipelinespec.PipelineDeploymentConfig{}
	if spec.GetDeploymentSpec() != nil {
		encoded, err := spec.GetDeploymentSpec().MarshalJSON()
		if err != nil {
			return nil, fmt.Errorf("the pipeline's deployment spec is unreadable: %w", err)
		}
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(encoded, deployment); err != nil {
			return nil, fmt.Errorf("the pipeline's deployment spec is unreadable: %w", err)
		}
	}
	planned := &plan{spec: spec, specStruct: specStruct, deployment: deployment}
	if len(spec.GetRoot().GetDag().GetTasks()) == 0 {
		return nil, fmt.Errorf("the pipeline has no tasks")
	}

	checker := &checker{plan: planned, kubernetes: platform.GetPlatforms()["kubernetes"], capabilities: capabilities, visited: map[string]bool{}}
	if config := checker.kubernetes.GetPipelineConfig(); config != nil {
		if config.GetWorkspace() != nil && len(capabilities.SupportedWorkspaceProvisioners) == 0 {
			checker.problems = append(checker.problems, unsupported{task: "(pipeline)", byExecutor: true, feature: "a workspace"})
		}
		// Workspace size and volume settings do not apply to a directory. The
		// rest of the configuration is Argo's.
		rest := proto.Clone(config).(*pipelinespec.PipelineConfig)
		rest.Workspace = nil
		if !proto.Equal(rest, &pipelinespec.PipelineConfig{}) {
			checker.reject("(pipeline)", "pipeline-level settings of the Argo Workflow, such as a time to live or a deadline")
		}
	}
	// Apply the Argo compiler's structural checks. They also catch recursion,
	// which the walk below would mistake for a shared component.
	if err := compiler.Accept(job, checker.kubernetes, structureOnly{}); err != nil {
		return nil, err
	}
	if err := checker.checkDAG(spec.GetRoot()); err != nil {
		return nil, err
	}
	if len(checker.problems) > 0 {
		descriptions := map[string]bool{}
		onlyTheExecutor := true
		for _, problem := range checker.problems {
			descriptions[problem.String()] = true
			onlyTheExecutor = onlyTheExecutor && problem.byExecutor
		}
		sorted := make([]string, 0, len(descriptions))
		for description := range descriptions {
			sorted = append(sorted, description)
		}
		sort.Strings(sorted)
		if onlyTheExecutor {
			return nil, fmt.Errorf("the configured executor cannot run this pipeline: %s. Use the Docker executor", strings.Join(sorted, "; "))
		}
		return nil, fmt.Errorf("the KFP runtime does not support this pipeline yet: %s. Run it on an Argo Workflows deployment", strings.Join(sorted, "; "))
	}
	return planned, nil
}

// structureOnly is a compiler visitor that only triggers those checks.
type structureOnly struct{}

func (structureOnly) Container(string, *pipelinespec.ComponentSpec, *pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec) error {
	return nil
}

func (structureOnly) Importer(string, *pipelinespec.ComponentSpec, *pipelinespec.PipelineDeploymentConfig_ImporterSpec) error {
	return nil
}

func (structureOnly) Resolver(string, *pipelinespec.ComponentSpec, *pipelinespec.PipelineDeploymentConfig_ResolverSpec) error {
	return nil
}

func (structureOnly) DAG(string, *pipelinespec.ComponentSpec, *pipelinespec.DagSpec) error {
	return nil
}

func (structureOnly) AddKubernetesSpec(string, *structpb.Struct) error { return nil }

// checker walks every DAG of a pipeline and collects what cannot run.
type checker struct {
	plan         *plan
	kubernetes   *pipelinespec.SinglePlatformSpec
	capabilities runtime.ExecutorCapabilities
	problems     []unsupported
	// visited holds checked DAG components, which tasks can share.
	visited map[string]bool
}

func (c *checker) reject(task, feature string) {
	c.problems = append(c.problems, unsupported{task: task, feature: feature})
}

// maxTaskNameLength is the width of model.Task's Name and DisplayName columns.
const maxTaskNameLength = 128

// checkDAG checks a DAG's tasks, recursively. It returns an error only for a
// malformed spec; unsupported features are collected.
func (c *checker) checkDAG(component *pipelinespec.ComponentSpec) error {
	tasks := component.GetDag().GetTasks()
	if err := checkDependencies(tasks); err != nil {
		return err
	}
	for name, task := range tasks {
		referenced := task.GetComponentRef().GetName()
		child := c.plan.spec.GetComponents()[referenced]
		if child == nil {
			return fmt.Errorf("task %q references component %q, which the pipeline spec does not define", name, referenced)
		}
		if utf8.RuneCountInString(name) > maxTaskNameLength || utf8.RuneCountInString(task.GetTaskInfo().GetName()) > maxTaskNameLength {
			// The database would reject every write of this task, so the run
			// would never end.
			c.reject(name, fmt.Sprintf("a name longer than %d characters, which the record of a task cannot hold", maxTaskNameLength))
		}
		if task.GetArtifactIterator() != nil {
			c.reject(name, "a loop over a list of artifacts")
		}
		if child.GetDag() != nil {
			if !c.visited[referenced] {
				c.visited[referenced] = true
				if err := c.checkDAG(child); err != nil {
					return err
				}
			}
			continue
		}
		if task.GetParameterIterator() != nil {
			// The SDK always wraps a loop body in a DAG component.
			c.reject(name, "a loop directly over a single component")
		}
		executor := c.plan.executorOf(child)
		switch {
		case executor.GetImporter() != nil:
			if task.GetTriggerPolicy().GetCondition() != "" {
				// The importer ignores conditions. The Argo compiler rejects
				// this too.
				c.reject(name, "a condition on a task that imports an artifact")
			}
			if executor.GetImporter().GetDownloadToWorkspace() {
				c.reject(name, "an importer that downloads to a workspace")
			}
			// Kubernetes mounts OCI models into pods; there is nothing to
			// download.
			if strings.HasPrefix(executor.GetImporter().GetArtifactUri().GetConstant().GetStringValue(), "oci://") {
				c.reject(name, "a model in an OCI image, which only Kubernetes can mount")
			}
			continue
		case executor.GetContainer() == nil:
			c.reject(name, "a component without a container")
			continue
		case driver.IsKubernetesPlatformOp(executor.GetContainer().GetImage()):
			c.reject(name, "a Kubernetes operation, such as creating or deleting a PVC")
		case strings.HasPrefix(executor.GetContainer().GetImage(), "-"):
			c.reject(name, fmt.Sprintf("%q as its image, which is not the name of one", executor.GetContainer().GetImage()))
		case len(executor.GetContainer().GetCommand()) == 0:
			// Reject this before anything has executed.
			c.reject(name, "a container without a command, which would rely on its image's entrypoint; name the command in the component")
		}
		// Reject what the executor would silently ignore.
		resources := executor.GetContainer().GetResources()
		if resources.GetAccelerator() != nil {
			c.reject(name, "an accelerator, such as a GPU")
		}
		if !c.capabilities.SupportsContainers && !runtime.IsLightweightPythonComponent(executor.GetContainer().GetCommand()) {
			c.problems = append(c.problems, unsupported{task: name, byExecutor: true,
				feature: "a component that needs its container image; without containers only lightweight Python components run"})
		}
		// The older number fields are still what some compiled pipelines carry.
		limited := resources.GetResourceCpuLimit() != "" || resources.GetResourceMemoryLimit() != "" ||
			resources.GetCpuLimit() != 0 || resources.GetMemoryLimit() != 0 //nolint:staticcheck
		if !c.capabilities.SupportsResourceLimits && limited {
			c.problems = append(c.problems, unsupported{task: name, byExecutor: true,
				feature: "a CPU or memory limit, which a host process is not held to"})
		}
		if _, configured := c.kubernetes.GetDeploymentSpec().GetExecutors()[child.GetExecutorLabel()]; configured {
			c.reject(name, "Kubernetes-specific settings, such as a Secret, volume or node selector")
		}
	}
	return nil
}

// dependencies returns the sibling tasks a task names, or whose outputs or
// status it consumes.
func dependencies(task *pipelinespec.PipelineTaskSpec) []string {
	names := map[string]bool{}
	for _, name := range task.GetDependentTasks() {
		names[name] = true
	}
	for _, parameter := range task.GetInputs().GetParameters() {
		if producer := parameter.GetTaskOutputParameter().GetProducerTask(); producer != "" {
			names[producer] = true
		}
		if producer := parameter.GetTaskFinalStatus().GetProducerTask(); producer != "" {
			names[producer] = true
		}
		// A fan-in need not list its producers as dependencies.
		for _, item := range parameter.GetParameterList().GetItems() {
			if producer := item.GetTaskOutputParameter().GetProducerTask(); producer != "" {
				names[producer] = true
			}
		}
	}
	for _, artifact := range task.GetInputs().GetArtifacts() {
		if producer := artifact.GetTaskOutputArtifact().GetProducerTask(); producer != "" {
			names[producer] = true
		}
		for _, item := range artifact.GetArtifactList().GetItems() {
			if producer := item.GetTaskOutputArtifact().GetProducerTask(); producer != "" {
				names[producer] = true
			}
		}
	}
	sorted := make([]string, 0, len(names))
	for name := range names {
		sorted = append(sorted, name)
	}
	sort.Strings(sorted)
	return sorted
}

// runsAfterCompletion reports whether a task runs after its dependencies
// whatever their outcome, like an exit handler.
func runsAfterCompletion(task *pipelinespec.PipelineTaskSpec) bool {
	return task.GetTriggerPolicy().GetStrategy() == pipelinespec.PipelineTaskSpec_TriggerPolicy_ALL_UPSTREAM_TASKS_COMPLETED
}

// checkDependencies rejects missing dependencies and cycles.
func checkDependencies(tasks map[string]*pipelinespec.PipelineTaskSpec) error {
	remaining := map[string][]string{}
	for name, task := range tasks {
		needs := dependencies(task)
		for _, dependency := range needs {
			if _, ok := tasks[dependency]; !ok {
				return fmt.Errorf("task %q depends on task %q, which the pipeline does not define", name, dependency)
			}
		}
		remaining[name] = needs
	}
	done := map[string]bool{}
	for len(remaining) > 0 {
		progressed := false
		for name, needs := range remaining {
			satisfied := true
			for _, dependency := range needs {
				satisfied = satisfied && done[dependency]
			}
			if satisfied {
				done[name] = true
				delete(remaining, name)
				progressed = true
			}
		}
		if !progressed {
			blocked := make([]string, 0, len(remaining))
			for name := range remaining {
				blocked = append(blocked, name)
			}
			sort.Strings(blocked)
			return fmt.Errorf("tasks %s depend on each other in a cycle", strings.Join(blocked, ", "))
		}
	}
	return nil
}
