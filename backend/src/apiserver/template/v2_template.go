// Copyright 2021-2023 The Kubeflow Authors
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

package template

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"strings"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/structpb"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	scheduledworkflow "github.com/kubeflow/pipelines/backend/src/crd/pkg/apis/scheduledworkflow/v1beta1"
	"github.com/kubeflow/pipelines/backend/src/v2/compiler"
	"github.com/kubeflow/pipelines/backend/src/v2/compiler/argocompiler"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	goyaml "gopkg.in/yaml.v3"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

type V2Spec struct {
	spec            *pipelinespec.PipelineSpec
	platformSpec    *pipelinespec.PlatformSpec
	templateOptions TemplateOptions
}

var _ Template = &V2Spec{}

var Launcher = ""

func NewGenericScheduledWorkflow(modelJob *model.Job) (*scheduledworkflow.ScheduledWorkflow, error) {
	swfGeneratedName, err := toSWFCRDResourceGeneratedName(modelJob.K8SName)
	if err != nil {
		return nil, util.Wrap(err, "Create job failed")
	}

	crdTrigger, err := modelToCRDTrigger(modelJob.Trigger)
	if err != nil {
		return nil, util.Wrap(err, "converting model trigger to crd trigger failed")
	}

	pluginsInput, err := modelPluginsInputToCRD(modelJob.PluginsInputString)
	if err != nil {
		return nil, util.Wrap(err, "Create job failed")
	}

	return &scheduledworkflow.ScheduledWorkflow{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "kubeflow.org/v2beta1",
			Kind:       "ScheduledWorkflow",
		},
		ObjectMeta: metav1.ObjectMeta{GenerateName: swfGeneratedName},
		Spec: scheduledworkflow.ScheduledWorkflowSpec{
			Enabled:           modelJob.Enabled,
			MaxConcurrency:    &modelJob.MaxConcurrency,
			Trigger:           crdTrigger,
			NoCatchup:         util.BoolPointer(modelJob.NoCatchup),
			ExperimentId:      modelJob.ExperimentId,
			PipelineId:        modelJob.PipelineId,
			PipelineVersionId: modelJob.PipelineVersionId,
			ServiceAccount:    modelJob.ServiceAccount,
			PluginsInput:      pluginsInput,
		},
	}, nil
}

func (t *V2Spec) PipelineSpec() *pipelinespec.PipelineSpec {
	return t.spec
}

func (t *V2Spec) PlatformSpec() *pipelinespec.PlatformSpec {
	return t.platformSpec
}

// ValidateJobInputs validates job runtime parameters without a full Argo workflow compilation.
func (t *V2Spec) ValidateJobInputs(modelJob *model.Job) error {
	job := &pipelinespec.PipelineJob{}
	jobRuntimeConfig, err := modelToPipelineJobRuntimeConfig(&modelJob.RuntimeConfig)
	if err != nil {
		return util.Wrap(err, "Failed to convert runtime config")
	}
	job.RuntimeConfig = jobRuntimeConfig
	return t.validatePipelineJobInputs(job)
}

// Converts modelJob to ScheduledWorkflow.
func (t *V2Spec) ScheduledWorkflow(modelJob *model.Job) (*scheduledworkflow.ScheduledWorkflow, error) {
	job := &pipelinespec.PipelineJob{}

	bytes, err := protojson.Marshal(t.spec)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed marshal pipeline spec to json")
	}
	spec := &structpb.Struct{}
	if err := protojson.Unmarshal(bytes, spec); err != nil {
		return nil, util.NewInternalServerError(err, "Failed to parse pipeline spec")
	}

	job.PipelineSpec = spec

	jobRuntimeConfig, err := modelToPipelineJobRuntimeConfig(&modelJob.RuntimeConfig)
	if err != nil {
		return nil, util.Wrap(err, "Failed to convert runtime config")
	}
	job.RuntimeConfig = jobRuntimeConfig

	// Parameter macros like [[CurrentTime]], [[RunUUID]], [[ScheduledTime]], [[Index]] are not formatted here.
	// They remain unformatted in the ScheduledWorkflow spec and will be formatted by the scheduled workflow controller
	if err = t.validatePipelineJobInputs(job); err != nil {
		return nil, util.Wrap(err, "invalid pipeline job inputs")
	}

	// Pick out Kubernetes platform configs
	var kubernetesSpec *pipelinespec.SinglePlatformSpec
	if t.platformSpec != nil {
		if _, ok := t.platformSpec.Platforms["kubernetes"]; ok {
			kubernetesSpec = t.platformSpec.Platforms["kubernetes"]
		}
	}

	var obj interface{}
	if util.CurrentExecutionType() == util.ArgoWorkflow {
		opts := &argocompiler.Options{
			CacheDisabled:          t.templateOptions.CacheDisabled,
			DefaultWorkspace:       t.templateOptions.DefaultWorkspace,
			MLPipelineTLSEnabled:   t.templateOptions.MLPipelineTLSEnabled,
			DefaultRunAsUser:       t.templateOptions.DefaultRunAsUser,
			DefaultRunAsGroup:      t.templateOptions.DefaultRunAsGroup,
			DefaultRunAsNonRoot:    t.templateOptions.DefaultRunAsNonRoot,
			DefaultHostUsers:       t.templateOptions.DefaultHostUsers,
			DefaultPVCStorageClass: t.templateOptions.DefaultPVCStorageClass,
			TokenReviewAudience:    common.GetTokenReviewAudience(),
		}
		obj, err = argocompiler.Compile(job, kubernetesSpec, opts)
	}
	if err != nil {
		return nil, util.Wrap(err, "Failed to compile job")
	}
	// currently, there is only Argo implementation, so it's using `ArgoWorkflow` for now
	// later on, if a new runtime support will be added, we need a way to switch/specify
	// runtime. i.e using ENV var
	executionSpec, err := util.NewExecutionSpecFromInterface(util.CurrentExecutionType(), obj)
	if err != nil {
		return nil, util.NewInternalServerError(err, "error creating execution spec")
	}
	// Overwrite namespace from the job object
	if modelJob.Namespace != "" {
		executionSpec.SetExecutionNamespace(modelJob.Namespace)
	}
	setDefaultServiceAccount(executionSpec, modelJob.ServiceAccount)
	// Disable istio sidecar injection if not specified
	executionSpec.SetAnnotationsToAllTemplatesIfKeyNotExist(util.AnnotationKeyIstioSidecarInject, util.AnnotationValueIstioSidecarInjectDisabled)
	parameters, err := StringMapToCRDParameters(string(modelJob.RuntimeConfig.Parameters))
	if err != nil {
		return nil, util.Wrap(err, "Converting runtime config's parameters to CDR parameters failed")
	}

	scheduledWorkflow, err := NewGenericScheduledWorkflow(modelJob)
	if err != nil {
		return nil, err
	}

	scheduledWorkflow.Spec.Workflow = &scheduledworkflow.WorkflowResource{
		Parameters: parameters,
		Spec:       executionSpec.ToStringForSchedule(),
	}

	scheduledWorkflow.Spec.ServiceAccount = executionSpec.ServiceAccount()

	return scheduledWorkflow, nil
}

func (t *V2Spec) GetTemplateType() TemplateType {
	return V2
}

func NewV2SpecTemplate(template []byte, opts TemplateOptions) (*V2Spec, error) {
	return parseTemplate(template, opts, V2)
}

// Shell commands in ordinary specifications often contain both "&&" and "*".
// Look for the start of an anchor name before attempting the alias optimization.
var yamlAnchorPattern = regexp.MustCompile(`&[a-zA-Z0-9_-]`)

// The upload factory starts with an unknown format so it can give legacy
// Argo users migration guidance. Both entry points decode the stream once.
func parseTemplate(template []byte, opts TemplateOptions, format TemplateType) (*V2Spec, error) {
	v2Spec := &V2Spec{templateOptions: opts}
	if spec, rest := readJSONPipeline(template); spec != nil {
		if err := validatePipelineSpec(spec, opts.StoredSpec); err != nil {
			return nil, err
		}
		v2Spec.spec = spec
		if len(rest) == 0 || bytes.Equal(bytes.TrimSpace(rest), []byte("null")) {
			return v2Spec, nil
		}
		if config, ok := kubernetesPlatformSpecFromJSON(rest); ok {
			v2Spec.platformSpec = config
			return v2Spec, nil
		}
		// The remaining documents may be YAML. Validate them as a stream
		// without passing the decoded JSON pipeline through YAML line folding.
		format = V2
		template = rest
	}
	mayHaveAliases := bytes.IndexByte(template, '*') >= 0 && yamlAnchorPattern.Match(template)
	decoder := goyaml.NewDecoder(bytes.NewReader(template))
	for {
		var value map[string]interface{}
		err := decoder.Decode(&value)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			var typeErr *goyaml.TypeError
			if format == Unknown && errors.As(err, &typeErr) {
				return nil, util.NewInvalidInputErrorWithDetails(ErrorInvalidPipelineSpec, "unknown template format")
			}
			return nil, util.NewInvalidInputErrorWithDetails(ErrorInvalidPipelineSpec, "failed to parse pipeline spec YAML: "+err.Error())
		}
		if format == Unknown && value["kind"] == "Workflow" {
			if apiVersion, _ := value["apiVersion"].(string); strings.HasPrefix(apiVersion, "argoproj.io/") {
				return nil, util.NewInvalidInputErrorWithDetails(ErrorInvalidPipelineSpec, "legacy Argo Workflow pipelines are no longer supported; rewrite the pipeline with the KFP v2 SDK and upload compiled PipelineSpec IR YAML")
			}
		}
		if spec := parsePipelineSpec(value, mayHaveAliases); spec != nil {
			if v2Spec.spec != nil {
				return nil, util.NewInvalidInputErrorWithDetails(ErrorInvalidPipelineSpec, "multiple pipeline specs provided")
			}
			if err := validatePipelineSpec(spec, opts.StoredSpec); err != nil {
				return nil, err
			}
			v2Spec.spec = spec
			format = V2
			continue
		}
		// yaml.v3 uses interface keys when a mapping includes a non-string key.
		// Only skip mappings without Kubernetes. Other shapes still need validation.
		switch platforms := value["platforms"].(type) {
		case nil:
			continue
		case map[string]interface{}:
			if _, ok := platforms["kubernetes"]; !ok {
				continue
			}
		case map[interface{}]interface{}:
			if _, ok := platforms["kubernetes"]; !ok {
				continue
			}
		}
		// Preserve YAML mappings with non-string keys in platform documents.
		valueBytes, err := goyaml.Marshal(&value)
		if err != nil {
			return nil, util.NewInvalidInputErrorWithDetails(ErrorInvalidPipelineSpec, fmt.Sprintf("unable to marshal this yaml document: %s", err.Error()))
		}
		platform, ok := parseKubernetesPlatformSpec(valueBytes)
		if !ok {
			if opts.StoredSpec {
				// Earlier servers ignored platform documents they could not decode.
				continue
			}
			return nil, util.NewInvalidInputErrorWithDetails(ErrorInvalidPlatformSpec, "invalid platform spec")
		}
		if platform != nil {
			if v2Spec.platformSpec != nil {
				return nil, util.NewInvalidInputErrorWithDetails(ErrorInvalidPlatformSpec, "multiple platform specs provided")
			}
			v2Spec.platformSpec = platform
		}
	}
	if format == Unknown {
		return nil, util.NewInvalidInputErrorWithDetails(ErrorInvalidPipelineSpec, "unknown template format")
	}
	if v2Spec.spec == nil {
		return nil, util.NewInvalidInputErrorWithDetails(ErrorInvalidPipelineSpec, "no pipeline spec is provided")
	}
	return v2Spec, nil
}

// The inline writer emits compact JSON with an optional platform document.
// Keep the normal YAML reader for other formats and document orders.
func readJSONPipeline(data []byte) (*pipelinespec.PipelineSpec, []byte) {
	data = bytes.TrimLeft(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), " \t\r\n")
	if len(data) == 0 || data[0] != '{' {
		return nil, nil
	}
	// A literal newline cannot occur within a JSON string. Only consume
	// a document marker followed by whitespace or the end of the line.
	pipeline, tail, found := bytes.Cut(data, []byte("\n---"))
	if !found {
		return pipelineSpecFromJSON(data), nil
	}
	line, rest, _ := bytes.Cut(tail, []byte("\n"))
	line = bytes.TrimSuffix(line, []byte("\r"))
	if len(line) > 0 {
		if line[0] != ' ' && line[0] != '\t' {
			return nil, nil
		}
		line = bytes.TrimLeft(line, " \t")
		if len(line) > 0 && line[0] != '#' {
			return nil, nil
		}
	}
	return pipelineSpecFromJSON(pipeline), rest
}

// OverrideV2PipelineName also writes qualified references into stored specs.
const pipelineNamePart = `[a-z0-9]([-a-z0-9]*[a-z0-9])?`

// Match the full name while retaining trailing dashes accepted by common.ValidatePipelineName.
var pipelineNamePattern = regexp.MustCompile(`^((namespace/` + pipelineNamePart + `/)?pipeline/)?(` + pipelineNamePart + `\.)*[a-z0-9][-a-z0-9]*$`)

// The previous unanchored pattern matched any lowercase ASCII letter or digit.
var storedPipelineNamePattern = regexp.MustCompile(`[a-z0-9]`)

func validatePipelineSpec(spec *pipelinespec.PipelineSpec, stored bool) error {
	if spec.GetSchemaVersion() != SCHEMA_VERSION_2_1_0 {
		return util.NewInvalidInputErrorWithDetails(ErrorInvalidPipelineSpec, fmt.Sprintf("KFP only supports schema version 2.1.0, but the pipeline spec has version %s", spec.GetSchemaVersion()))
	}
	namePattern := pipelineNamePattern
	if stored {
		namePattern = storedPipelineNamePattern
	}
	if !namePattern.MatchString(spec.GetPipelineInfo().GetName()) {
		return util.NewInvalidInputErrorWithDetails(ErrorInvalidPipelineSpec, "invalid v2 pipeline spec: pipeline's name must contain only lowercase alphanumeric characters, '-' or '.', and must start with an alphanumeric character")
	}
	if err := compiler.ValidateStaticLists(spec); err != nil {
		return util.NewInvalidInputErrorWithDetails(ErrorInvalidPipelineSpec, fmt.Sprintf("invalid v2 pipeline spec: %s", err.Error()))
	}
	return nil
}

func parsePipelineSpec(value map[string]interface{}, mayHaveAliases bool) *pipelinespec.PipelineSpec {
	if value["root"] == nil {
		return nil
	}
	var deployment *structpb.Struct
	if mayHaveAliases {
		value, deployment = splitYAMLDeployment(value)
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	spec := pipelineSpecFromJSON(data)
	if spec != nil && deployment != nil {
		spec.DeploymentSpec = deployment
	}
	return spec
}

// An executor may occur many times through YAML aliases. Convert the untyped
// deployment directly, while protojson still validates all typed fields. Leave
// duplicate spellings and unsupported YAML values to the original decoder.
func splitYAMLDeployment(value map[string]any) (map[string]any, *structpb.Struct) {
	key := "deploymentSpec"
	if _, ok := value[key]; !ok {
		key = "deployment_spec"
	} else if _, duplicate := value["deployment_spec"]; duplicate {
		return value, nil
	}
	fields, ok := value[key].(map[string]any)
	if !ok {
		return value, nil
	}
	deployment := YAMLMapToStruct(fields)
	if deployment == nil {
		return value, nil
	}
	typed := maps.Clone(value)
	delete(typed, key)
	return typed, deployment
}

func pipelineSpecFromJSON(data []byte) *pipelinespec.PipelineSpec {
	var spec pipelinespec.PipelineSpec
	if protojson.Unmarshal(data, &spec) != nil || spec.GetPipelineInfo().GetName() == "" || spec.GetRoot() == nil {
		return nil
	}
	return &spec
}

func (t *V2Spec) Bytes() []byte {
	if t == nil {
		return nil
	}
	manifest, err := t.encodeManifest(yaml.JSONToYAML)
	if err != nil {
		return nil
	}
	return manifest
}

// EscapeYAMLControls keeps compact JSON readable by older servers that
// parse stored manifests as YAML. YAML folds U+0085 into a space and
// rejects DEL, the remaining C1 characters, U+FFFE and U+FFFF.
func EscapeYAMLControls(data []byte) []byte {
	// YAML also folds whitespace around U+2028 and U+2029. Check the
	// leading UTF-8 bytes first to avoid allocating for ordinary specs.
	if bytes.IndexByte(data, 0x7f) < 0 && bytes.IndexByte(data, 0xc2) < 0 && bytes.IndexByte(data, 0xe2) < 0 && bytes.IndexByte(data, 0xef) < 0 {
		return data
	}
	var out []byte
	start := 0
	for i, r := range string(data) {
		if (r < 0x7f || r > 0x9f) && r != 0x2028 && r != 0x2029 && r != 0xfffe && r != 0xffff {
			continue
		}
		out = append(out, data[start:i]...)
		out = fmt.Appendf(out, `\u%04x`, r)
		start = i + utf8.RuneLen(r)
	}
	if start == 0 {
		return data
	}
	return append(out, data[start:]...)
}

func (t *V2Spec) encodeManifest(format func([]byte) ([]byte, error)) ([]byte, error) {
	encode := func(message proto.Message) ([]byte, error) {
		data, err := protojson.Marshal(message)
		if err != nil {
			return nil, err
		}
		return format(data)
	}
	manifest, err := encode(t.spec)
	if err != nil || t.platformSpec == nil {
		return manifest, err
	}
	platform, err := encode(t.platformSpec)
	if err != nil {
		return nil, err
	}
	manifest = append(manifest, "\n---\n"...)
	return append(manifest, platform...), nil
}

func (t *V2Spec) IsV2() bool {
	return true
}

func (t *V2Spec) V2PipelineName() string {
	if t == nil {
		return ""
	}
	return t.spec.GetPipelineInfo().GetName()
}

func (t *V2Spec) OverrideV2PipelineName(name, namespace string) {
	if t == nil {
		return
	}
	var pipelineRef string
	if namespace != "" {
		pipelineRef = fmt.Sprintf("namespace/%s/pipeline/%s", namespace, name)
	} else {
		pipelineRef = fmt.Sprintf("pipeline/%s", name)
	}
	t.spec.PipelineInfo.Name = pipelineRef
}

func (t *V2Spec) ParametersJSON() (string, error) {
	// TODO(v2): implement this after pipeline spec can contain parameter defaults
	return "[]", nil
}

// PipelineJob returns the pipeline spec with macros expanded and inputs
// validated, for any engine to execute.
func (t *V2Spec) PipelineJob(modelRun *model.Run, options RunWorkflowOptions) (*pipelinespec.PipelineJob, error) {
	bytes, err := protojson.Marshal(t.spec)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to marshal pipeline spec to json")
	}
	spec := &structpb.Struct{}
	if err := protojson.Unmarshal(bytes, spec); err != nil {
		return nil, util.NewInternalServerError(err, "Failed to parse pipeline spec")
	}
	job := &pipelinespec.PipelineJob{PipelineSpec: spec, DisplayName: modelRun.DisplayName}
	jobRuntimeConfig, err := modelToPipelineJobRuntimeConfig(&modelRun.RuntimeConfig)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to convert to PipelineJob RuntimeConfig")
	}
	job.RuntimeConfig = jobRuntimeConfig

	// Format parameters to expand macros like [[CurrentTime]], [[RunUUID]], [[ScheduledTime]], [[Index]].
	// Uses NewSWFParameterFormatter to support all macros. For standalone runs, [[ScheduledTime]] and [[Index]] remain unformatted

	if job.RuntimeConfig != nil && len(job.RuntimeConfig.GetParameterValues()) > 0 {
		scheduledEpoch := int64(-1) // disabled by default

		if modelRun.ScheduledAtInSec > 0 {
			scheduledEpoch = modelRun.ScheduledAtInSec
		}
		index := int64(-1)
		if options.RecurringRunIndex != nil {
			index = *options.RecurringRunIndex
		}
		formatter := util.NewSWFParameterFormatter(
			options.RunID,
			scheduledEpoch,
			options.RunAt,
			index,
		)
		for _, value := range job.RuntimeConfig.GetParameterValues() {
			formatParameterMacros(value, formatter)
		}
	}
	if err = t.validatePipelineJobInputs(job); err != nil {
		return nil, util.Wrap(err, "invalid pipeline job inputs")
	}
	return job, nil
}

func (t *V2Spec) RunWorkflow(modelRun *model.Run, options RunWorkflowOptions) (util.ExecutionSpec, error) {
	job, err := t.PipelineJob(modelRun, options)
	if err != nil {
		return nil, err
	}
	// Pick out Kubernetes platform configs
	var kubernetesSpec *pipelinespec.SinglePlatformSpec
	if t.platformSpec != nil {
		if _, ok := t.platformSpec.Platforms["kubernetes"]; ok {
			kubernetesSpec = t.platformSpec.Platforms["kubernetes"]
		}
	}

	var obj interface{}
	if util.CurrentExecutionType() == util.ArgoWorkflow {
		opts := &argocompiler.Options{
			CacheDisabled:          t.templateOptions.CacheDisabled,
			DefaultWorkspace:       t.templateOptions.DefaultWorkspace,
			MLPipelineTLSEnabled:   t.templateOptions.MLPipelineTLSEnabled,
			DefaultRunAsUser:       t.templateOptions.DefaultRunAsUser,
			DefaultRunAsGroup:      t.templateOptions.DefaultRunAsGroup,
			DefaultRunAsNonRoot:    t.templateOptions.DefaultRunAsNonRoot,
			DefaultHostUsers:       t.templateOptions.DefaultHostUsers,
			DefaultPVCStorageClass: t.templateOptions.DefaultPVCStorageClass,
			TokenReviewAudience:    common.GetTokenReviewAudience(),
		}
		obj, err = argocompiler.Compile(job, kubernetesSpec, opts)
	}
	if err != nil {
		return nil, util.Wrap(err, "Failed to compile job")
	}
	executionSpec, err := util.NewExecutionSpecFromInterface(util.CurrentExecutionType(), obj)
	if err != nil {
		return nil, util.Wrap(err, "Error creating execution spec")
	}
	// Overwrite namespace from the run object
	if modelRun.Namespace != "" {
		executionSpec.SetExecutionNamespace(modelRun.Namespace)
	}
	setDefaultServiceAccount(executionSpec, modelRun.ServiceAccount)
	// Disable istio sidecar injection if not specified
	executionSpec.SetAnnotationsToAllTemplatesIfKeyNotExist(util.AnnotationKeyIstioSidecarInject, util.AnnotationValueIstioSidecarInjectDisabled)
	// Add label to the workflow so it can be persisted by persistent agent later.
	executionSpec.SetLabels(util.LabelKeyWorkflowRunId, options.RunID)
	// Add run name annotation to the workflow so that it can be logged by the Metadata Writer.
	executionSpec.SetAnnotations(util.AnnotationKeyRunName, modelRun.DisplayName)
	// Replace {{workflow.uid}} with runId
	err = executionSpec.ReplaceUID(options.RunID)
	if err != nil {
		return nil, util.NewInternalServerError(err, "Failed to replace workflow ID")
	}
	executionSpec.SetPodMetadataLabels(util.LabelKeyWorkflowRunId, options.RunID)
	return executionSpec, nil
}

func (t *V2Spec) IsCacheDisabled() bool {
	return t.templateOptions.CacheDisabled
}

func IsPlatformSpecWithKubernetesConfig(template []byte) bool {
	config, _ := parseKubernetesPlatformSpec(template)
	return config != nil
}

func parseKubernetesPlatformSpec(data []byte) (*pipelinespec.PlatformSpec, bool) {
	if !json.Valid(data) {
		var err error
		data, err = yaml.YAMLToJSON(data)
		if err != nil {
			return nil, false
		}
	}
	return kubernetesPlatformSpecFromJSON(data)
}

// A valid platform document without Kubernetes configuration is ignored.
// Only a decoding failure calls for a retry through the YAML reader.
func kubernetesPlatformSpecFromJSON(data []byte) (*pipelinespec.PlatformSpec, bool) {
	var spec pipelinespec.PlatformSpec
	if protojson.Unmarshal(data, &spec) != nil {
		return nil, false
	}
	if _, ok := spec.Platforms["kubernetes"]; !ok {
		return nil, true
	}
	return &spec, true
}

func (t *V2Spec) validatePipelineJobInputs(job *pipelinespec.PipelineJob) error {
	// If the pipeline requires no input, t.spec.GetRoot().GetInputDefinitions() will be nil,
	// but we still need to verify that no extra parameters are provided.
	requiredParams := make(map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec)
	if t.spec.GetRoot().GetInputDefinitions() != nil {
		requiredParams = t.spec.GetRoot().GetInputDefinitions().GetParameters()
	}

	runtimeConfig := job.GetRuntimeConfig()
	if runtimeConfig == nil {
		if len(requiredParams) != 0 {
			requiredParamNames := make([]string, 0)
			for name := range requiredParams {
				requiredParamNames = append(requiredParamNames, name)
			}
			return util.NewInvalidInputError(
				"pipeline requiring input has no parameter(s) provided. Need parameter(s): %s",
				strings.Join(requiredParamNames, ", "),
			)
		} else {
			// both required parameters and inputs are empty
			return nil
		}
	}

	// Verify that required parameters are provided
	for name, param := range requiredParams {
		if input, ok := runtimeConfig.GetParameterValues()[name]; !ok {
			// If the parameter is optional, or there is a default value, it's ok to not have a user input
			if !param.GetIsOptional() && param.GetDefaultValue() == nil {
				return util.NewInvalidInputError("parameter %s is not optional, yet has neither default value "+
					"nor user provided value", name)
			}
		} else {
			// Verify the parameter type is correct
			switch param.GetParameterType() {
			case pipelinespec.ParameterType_PARAMETER_TYPE_ENUM_UNSPECIFIED:
				return util.NewInvalidInputError("%s", fmt.Sprintf("input parameter %s has unspecified type", name))
			case pipelinespec.ParameterType_NUMBER_DOUBLE, pipelinespec.ParameterType_NUMBER_INTEGER:
				if _, ok := input.GetKind().(*structpb.Value_NumberValue); !ok {
					return util.NewInvalidInputError("input parameter %s requires type double or integer, "+
						"but the parameter value is not of number value type", name)
				}
			case pipelinespec.ParameterType_STRING:
				if _, ok := input.GetKind().(*structpb.Value_StringValue); !ok {
					return util.NewInvalidInputError("input parameter %s requires type string, but the "+
						"input parameter is not of string value type", name)
				}
			case pipelinespec.ParameterType_BOOLEAN:
				if _, ok := input.GetKind().(*structpb.Value_BoolValue); !ok {
					return util.NewInvalidInputError("input parameter %s requires type bool, but the input "+
						"parameter is not of bool value type", name)
				}
			case pipelinespec.ParameterType_LIST:
				if _, ok := input.GetKind().(*structpb.Value_ListValue); !ok {
					return util.NewInvalidInputError("input parameter %s requires type list, but the input "+
						"parameter is not of list value type", name)
				}
			case pipelinespec.ParameterType_STRUCT:
				if _, ok := input.GetKind().(*structpb.Value_StructValue); !ok {
					return util.NewInvalidInputError("input parameter %s requires type struct, but the input "+
						"parameter is not of struct value type", name)
				}
			case pipelinespec.ParameterType_TASK_FINAL_STATUS:
				return util.NewInvalidInputError("input parameter %s requires type TASK_FINAL_STATUS, which is "+
					"invalid for root component", name)
			default:
				return util.NewInvalidInputError("input parameter %s requires type unknown", name)
			}

			// Validate against literal constraints if specified using shared helper
			if err := util.ValidateLiteralParameter(name, input, param.GetLiterals()); err != nil {
				return util.NewInvalidInputError("%s", err.Error())
			}
		}
	}

	// Verify that only required parameters are provided
	extraParams := make([]string, 0)
	for name := range runtimeConfig.GetParameterValues() {
		if _, ok := requiredParams[name]; !ok {
			extraParams = append(extraParams, name)
		}
	}
	if len(extraParams) > 0 {
		return util.NewInvalidInputError("parameter(s) provided are not required by pipeline: %s",
			strings.Join(extraParams, ", "))
	}

	return nil
}

// modelPluginsInputToCRD converts the JSON-encoded plugins_input string from
// the model layer into the map[string]apiextensionsv1.JSON representation
// used by the ScheduledWorkflow CRD spec.
func modelPluginsInputToCRD(lt *model.LargeText) (map[string]apiextensionsv1.JSON, error) {
	if lt == nil || *lt == "" {
		return nil, nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(*lt), &raw); err != nil {
		return nil, fmt.Errorf("invalid plugins_input JSON: %w", err)
	}
	result := make(map[string]apiextensionsv1.JSON, len(raw))
	for k, v := range raw {
		result[k] = apiextensionsv1.JSON{Raw: v}
	}
	return result, nil
}

// Format nested values as well as strings, matching embedded schedule expansion.
func formatParameterMacros(value *structpb.Value, formatter *util.ParameterFormatter) {
	if value == nil {
		return
	}
	switch kind := value.Kind.(type) {
	case *structpb.Value_StringValue:
		kind.StringValue = formatter.Format(kind.StringValue)
	case *structpb.Value_ListValue:
		for _, item := range kind.ListValue.Values {
			formatParameterMacros(item, formatter)
		}
	case *structpb.Value_StructValue:
		for _, item := range kind.StructValue.Fields {
			formatParameterMacros(item, formatter)
		}
	}
}
