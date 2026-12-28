// Copyright 2018 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package template

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kubeflow/pipelines/backend/src/apiserver/config/proxy"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	scheduleutil "github.com/kubeflow/pipelines/backend/src/crd/controller/scheduledworkflow/util"
	scheduledworkflow "github.com/kubeflow/pipelines/backend/src/crd/pkg/apis/scheduledworkflow/v1beta1"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	structpb "google.golang.org/protobuf/types/known/structpb"
	goyaml "gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

func TestParseSpecFormat(t *testing.T) {
	for _, test := range []struct {
		template string
		wantErr  string
	}{
		{loadYaml(t, "testdata/hello_world.yaml"), ""},
		{loadYaml(t, "testdata/pipeline_with_volume.yaml"), ""},
		{"apiVersion: argoproj.io/v1alpha1\nkind: Workflow", "Argo Workflow pipelines are no longer supported"},
		{awfTemplate, "Argo Workflow pipelines are no longer supported"},
		{"apiVersion: argoproj.io/v1alpha2\nkind: Workflow", "Argo Workflow pipelines are no longer supported"},
		{"apiVersion: pipelines.kubeflow.org/v1alpha1\nkind: Workflow", "unknown template format"},
		{"apiVersion: argoproj.io/v1alpha1\nkind: CronWorkflow", "unknown template format"},
		{"", "unknown template format"},
		{"{}", "unknown template format"},
		{`{"abc": "def", "b": {"key": 3}}`, "unknown template format"},
		{"not a valid spec", "unknown template format"},
		{"'", "failed to parse pipeline spec YAML"},
		{"[", "failed to parse pipeline spec YAML"},
		{"%", "failed to parse pipeline spec YAML"},
	} {
		tmpl, err := New([]byte(test.template), TemplateOptions{})
		if test.wantErr != "" {
			require.ErrorContains(t, err, test.wantErr, test.template)
			continue
		}
		require.NoError(t, err)
		assert.Equal(t, V2, tmpl.GetTemplateType())
	}
}

func TestNewTemplateJSONDocuments(t *testing.T) {
	// A literal Unicode next-line character is data in JSON but a line break in YAML.
	const pipeline = `{"pipelineInfo":{"name":"inline","description":"first` + "\u0085" + `second"},"schemaVersion":"2.1.0","root":{"dag":{}}}`
	const platform = `{"platforms":{"kubernetes":{}}}`
	for _, suffix := range []string{
		"", "\n---\nnull", "\n---\n{}", "\n---\n" + `{"platforms":{}}`,
		"\n---\n" + `{"platforms":{"other":{}}}`, "\n---\n" + platform,
	} {
		spec, err := NewV2SpecTemplate([]byte(pipeline+suffix), TemplateOptions{})
		require.NoError(t, err)
		assert.Equal(t, "first\u0085second", spec.PipelineSpec().GetPipelineInfo().GetDescription())
		assert.Equal(t, strings.HasSuffix(suffix, platform), spec.PlatformSpec() != nil)
	}
	_, err := New([]byte(pipeline+"\n---\n"+pipeline), TemplateOptions{})
	require.ErrorContains(t, err, "multiple pipeline specs")
	_, err = New([]byte(strings.Replace(pipeline, "2.1.0", "2.0.0", 1)), TemplateOptions{})
	require.ErrorContains(t, err, "KFP only supports schema version 2.1.0")
}

func TestNewTemplateJSONPipelineWithYAMLPlatform(t *testing.T) {
	const pipeline = `{"pipelineInfo":{"name":"inline","description":"first` + "\u0085" + `second"},"schemaVersion":"2.1.0","root":{"dag":{}}}`
	const platform = "platforms:\n  kubernetes: {}\n"
	for _, sep := range []string{"\n---\n", "\r\n---\r\n"} {
		tmpl, err := NewV2SpecTemplate([]byte(pipeline+sep+platform), TemplateOptions{})
		require.NoError(t, err)
		require.NotNil(t, tmpl.PlatformSpec())
		assert.Equal(t, "first\u0085second", tmpl.PipelineSpec().GetPipelineInfo().GetDescription())
	}
	_, err := New([]byte(pipeline+"\n---\nplatforms: ["), TemplateOptions{})
	require.Error(t, err)
	_, err = New([]byte(pipeline+"\n---\n"+platform+"---\n"+platform), TemplateOptions{})
	require.ErrorContains(t, err, "multiple platform specs")
}

func TestJSONPipelineBoundaries(t *testing.T) {
	const pipeline = `{"pipelineInfo":{"name":"inline","description":"a` + "\u0085" + `b"},"schemaVersion":"2.1.0","root":{"dag":{}}}`
	for _, prefix := range []string{"", "\ufeff", " \n"} {
		for _, sep := range []string{"\n---  \n", "\r\n---\t\r\n", "\n--- # platform\n", "\n---\n"} {
			tmpl, err := NewV2SpecTemplate([]byte(prefix+pipeline+sep+"platforms: {kubernetes: {}}"), TemplateOptions{})
			require.NoError(t, err)
			require.NotNil(t, tmpl.PlatformSpec())
			assert.Equal(t, "a\u0085b", tmpl.PipelineSpec().GetPipelineInfo().GetDescription())
		}
	}
}

func TestPlatformDocumentValidation(t *testing.T) {
	for _, pipeline := range []string{
		`{"pipelineInfo":{"name":"valid"},"schemaVersion":"2.1.0","root":{"dag":{}}}`,
		"pipelineInfo: {name: valid}\nschemaVersion: 2.1.0\nroot: {dag: {}}",
	} {
		parse := func(platform string) (*V2Spec, error) {
			return NewV2SpecTemplate([]byte(pipeline+"\n---\nplatforms: "+platform), TemplateOptions{})
		}
		for _, key := range []string{"other", "true", "42"} {
			tmpl, err := parse("{" + key + ": {custom: true}}")
			if assert.NoError(t, err, "platform key %s", key) {
				assert.Nil(t, tmpl.PlatformSpec())
			}
		}
		tmpl, err := parse("{42: {}, kubernetes: {}}")
		require.NoError(t, err)
		assert.NotNil(t, tmpl.PlatformSpec())
	}
}

func TestInvalidPlatformDocument(t *testing.T) {
	for _, pipeline := range []string{
		`{"pipelineInfo":{"name":"valid"},"schemaVersion":"2.1.0","root":{"dag":{}}}`,
		"pipelineInfo: {name: valid}\nschemaVersion: 2.1.0\nroot: {dag: {}}",
	} {
		for _, platform := range []string{
			`{"platforms":{"kubernetes":"bad"}}`,
			"platforms: {kubernetes: {unknownField: true}}",
			"platforms: {true: {}, kubernetes: bad}",
			"platforms: []",
		} {
			_, err := New([]byte(pipeline+"\n---\n"+platform), TemplateOptions{})
			assert.ErrorContains(t, err, "invalid platform spec")
		}
	}
}

func TestPipelineNameValidation(t *testing.T) {
	for _, raw := range []string{
		`{"pipelineInfo":{"name":"NAME"},"schemaVersion":"2.1.0","root":{"dag":{}}}`,
		"pipelineInfo: {name: 'NAME'}\nschemaVersion: 2.1.0\nroot: {dag: {}}",
	} {
		for _, name := range []string{"a", "foo-bar.v2", "hello-world-", "pipeline/foo", "namespace/my-ns/pipeline/foo.v2"} {
			_, err := New([]byte(strings.Replace(raw, "NAME", name, 1)), TemplateOptions{})
			assert.NoError(t, err, name)
		}
		for _, name := range []string{"My Pipeline!", "ok name!", "-bad", "bad.", "a..b", "pipeline/-bad", "namespace/ns/pipeline/x!"} {
			_, err := New([]byte(strings.Replace(raw, "NAME", name, 1)), TemplateOptions{})
			assert.ErrorContains(t, err, "invalid v2 pipeline spec", name)
		}
	}
}

func TestNewTemplateDocumentOrder(t *testing.T) {
	docs := strings.Split(loadYaml(t, "testdata/pipeline_with_volume.yaml"), "\n---\n")
	pipeline, platform := docs[0], docs[1]
	reversed := platform + "\n---\n" + pipeline
	tmpl, err := New([]byte(reversed), TemplateOptions{})
	require.NoError(t, err)
	require.NotNil(t, tmpl.(*V2Spec).PlatformSpec())

	_, err = New([]byte(reversed+"\n---\n"+pipeline), TemplateOptions{})
	require.ErrorContains(t, err, "multiple pipeline specs provided")
	_, err = New([]byte(reversed+"\n---\n"+platform), TemplateOptions{})
	require.ErrorContains(t, err, "multiple platform specs provided")

	// Platform mappings can use YAML keys that encoding/json cannot marshal directly.
	mixed := "platforms: {kubernetes: {deploymentSpec: {executors: {echo: {true: x, 1: y}}}}}"
	tmpl, err = New([]byte(pipeline+"\n---\n"+mixed), TemplateOptions{})
	require.NoError(t, err)
	spec := tmpl.(*V2Spec).PlatformSpec()
	require.NotNil(t, spec)
	assert.Equal(t, map[string]interface{}{"true": "x", "1": "y"}, spec.Platforms["kubernetes"].DeploymentSpec.Executors["echo"].AsMap())
}

func TestNewTemplateRejectsArgoWithMigrationGuidance(t *testing.T) {
	for _, input := range []string{
		awfTemplate,
		`{"apiVersion":"argoproj.io/v1alpha2","kind":"Workflow","spec":{}}`,
		"---\n# historical workflow\napiVersion: argoproj.io/v1alpha1\nkind: Workflow\n",
	} {
		t.Run(input, func(t *testing.T) {
			tmpl, err := New([]byte(input), TemplateOptions{})
			require.Error(t, err)
			assert.Nil(t, tmpl)
			assert.Contains(t, err.Error(), "Argo Workflow pipelines are no longer supported")
			assert.Contains(t, err.Error(), "rewrite the pipeline with the KFP v2 SDK")
			assert.Contains(t, err.Error(), "upload compiled PipelineSpec IR YAML")
			assert.NotContains(t, err.Error(), "failed to parse pipeline spec YAML")
		})
	}
}

func TestNewTemplateMalformedYAML(t *testing.T) {
	_, err := New([]byte("'"), TemplateOptions{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to parse pipeline spec YAML")
}

func TestNewTemplateValidNonPipelineYAML(t *testing.T) {
	_, err := New([]byte("key: value"), TemplateOptions{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown template format")
}

func unmarshalWf(yamlStr string) *v1alpha1.Workflow {
	var wf v1alpha1.Workflow
	err := yaml.Unmarshal([]byte(yamlStr), &wf)
	if err != nil {
		panic(err)
	}
	return &wf
}

var awfTemplate = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  generateName: hello-world-
spec:
  entrypoint: whalesay
  templates:
  - name: whalesay
    inputs:
      parameters:
      - name: dup
        value: "value1"
    container:
      image: docker/whalesay:latest`

var defaultPVC = &corev1.PersistentVolumeClaimSpec{
	AccessModes: []corev1.PersistentVolumeAccessMode{
		corev1.ReadWriteMany,
	},
	StorageClassName: util.StringPointer("my-storage"),
}

func TestToSwfCRDResourceGeneratedName_SpecialCharsAndSpace(t *testing.T) {
	name, err := toSWFCRDResourceGeneratedName("! HaVe ä £unky name")
	assert.Nil(t, err)
	assert.Equal(t, name, "haveunkyname")
}

func TestToSwfCRDResourceGeneratedName_TruncateLongName(t *testing.T) {
	name, err := toSWFCRDResourceGeneratedName("AloooooooooooooooooongName")
	assert.Nil(t, err)
	assert.Equal(t, name, "aloooooooooooooooooongnam")
}

func TestToSwfCRDResourceGeneratedName_EmptyName(t *testing.T) {
	name, err := toSWFCRDResourceGeneratedName("")
	assert.Nil(t, err)
	assert.Equal(t, name, "job-")
}

func TestModelToCRDTrigger_Cron(t *testing.T) {
	inputModelTrigger := model.Trigger{
		CronSchedule: model.CronSchedule{
			CronScheduleStartTimeInSec: util.Int64Pointer(1),
			CronScheduleEndTimeInSec:   util.Int64Pointer(10),
			Cron:                       util.StringPointer("1 * * * *"),
		},
	}
	expectedCRDTrigger := scheduledworkflow.Trigger{
		CronSchedule: &scheduledworkflow.CronSchedule{
			Cron:      "1 * * * *",
			StartTime: &metav1.Time{Time: time.Unix(1, 0)},
			EndTime:   &metav1.Time{Time: time.Unix(10, 0)},
		},
	}

	actualCRDTrigger, err := modelToCRDTrigger(inputModelTrigger)
	assert.Nil(t, err)
	assert.Equal(t, expectedCRDTrigger, actualCRDTrigger)
}

func loadYaml(t *testing.T, path string) string {
	res, err := os.ReadFile(path)
	if err != nil {
		t.Error(err)
	}
	return string(res)
}

func TestIsPlatformSpecWithKubernetesConfig(t *testing.T) {
	template := loadYaml(t, "testdata/pipeline_with_volume.yaml")
	splitTemplate := strings.Split(template, "\n---\n")
	assert.True(t, IsPlatformSpecWithKubernetesConfig([]byte(splitTemplate[1])))
	assert.False(t, IsPlatformSpecWithKubernetesConfig([]byte(splitTemplate[0])))
	assert.False(t, IsPlatformSpecWithKubernetesConfig([]byte(" ")))
}

func TestNewTemplate_V2(t *testing.T) {
	template := loadYaml(t, "testdata/hello_world.yaml")
	var yamlData map[string]interface{}
	err := goyaml.Unmarshal([]byte(template), &yamlData)
	assert.Nil(t, err)
	jsonData, err := json.Marshal(yamlData)
	assert.Nil(t, err)
	var expectedSpec pipelinespec.PipelineSpec
	err = protojson.Unmarshal(jsonData, &expectedSpec)
	assert.Nil(t, err)
	expectedTemplate := &V2Spec{
		spec:            &expectedSpec,
		templateOptions: TemplateOptions{DefaultWorkspace: defaultPVC},
	}
	templateV2Spec, err := New([]byte(template), TemplateOptions{DefaultWorkspace: defaultPVC})
	assert.Nil(t, err)
	assert.Equal(t, expectedTemplate, templateV2Spec)
}

func TestNewTemplate_WithPlatformSpec(t *testing.T) {
	template := loadYaml(t, "testdata/pipeline_with_volume.yaml")
	var expectedPipelineSpec pipelinespec.PipelineSpec
	var expectedPlatformSpec pipelinespec.PlatformSpec

	splitTemplate := strings.Split(template, "\n---\n")
	var pipelineSpecData map[string]interface{}
	err := goyaml.Unmarshal([]byte(splitTemplate[0]), &pipelineSpecData)
	assert.Nil(t, err)
	jsonData, err := json.Marshal(pipelineSpecData)
	assert.Nil(t, err)
	protojson.Unmarshal(jsonData, &expectedPipelineSpec)

	var platformSpecData map[string]interface{}
	err = goyaml.Unmarshal([]byte(splitTemplate[1]), &platformSpecData)
	assert.Nil(t, err)
	jsonData, err = json.Marshal(platformSpecData)
	assert.Nil(t, err)
	protojson.Unmarshal(jsonData, &expectedPlatformSpec)

	expectedTemplate := &V2Spec{
		spec:            &expectedPipelineSpec,
		platformSpec:    &expectedPlatformSpec,
		templateOptions: TemplateOptions{DefaultWorkspace: defaultPVC},
	}
	templateV2Spec, err := New([]byte(template), TemplateOptions{DefaultWorkspace: defaultPVC})
	assert.Nil(t, err)
	assert.Equal(t, expectedTemplate, templateV2Spec)
}

func TestNewTemplate_V2_InvalidSchemaVersion(t *testing.T) {
	template := loadYaml(t, "testdata/hello_world_schema_2_0_0.yaml")
	_, err := New([]byte(template), TemplateOptions{CacheDisabled: true, DefaultWorkspace: defaultPVC})
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "KFP only supports schema version 2.1.0")
}

func TestNewTemplate_V2_InvalidStaticList(t *testing.T) {
	// A static parameter list needs at least one task output or pipeline input.
	template := `
pipelineInfo:
  name: static-list
schemaVersion: 2.1.0
sdkVersion: kfp-2.16.0
root:
  dag:
    tasks:
      consume:
        componentRef:
          name: comp-consume
        inputs:
          parameters:
            values:
              parameterList:
                items:
                - constant: a
components:
  comp-consume:
    executorLabel: exec-consume
    inputDefinitions:
      parameters:
        values:
          parameterType: LIST
`
	_, err := New([]byte(template), TemplateOptions{DefaultWorkspace: defaultPVC})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "at least one reference item")
}

// Verify that the V2Spec object created from Bytes() method is the same as the original object.
// The byte slice may be slightly different from the original input during the conversion,
// so we verify the parsed object.
func TestBytes_V2_WithExecutorConfig(t *testing.T) {
	template := loadYaml(t, "testdata/pipeline_with_volume.yaml")
	templateV2Spec, _ := New([]byte(template), TemplateOptions{CacheDisabled: true, DefaultWorkspace: defaultPVC})
	templateBytes := templateV2Spec.Bytes()
	newTemplateV2Spec, err := New(templateBytes, TemplateOptions{CacheDisabled: true, DefaultWorkspace: defaultPVC})
	assert.Nil(t, err)
	assert.Equal(t, templateV2Spec, newTemplateV2Spec)
}

// Verify that the V2Spec object created from Bytes() method is the same as the original object.
// The byte slice may be slightly different from the original input during the conversion,
// so we verify the parsed object.
func TestBytes_V2(t *testing.T) {
	template := loadYaml(t, "testdata/hello_world.yaml")
	templateV2Spec, _ := New([]byte(template), TemplateOptions{CacheDisabled: true, DefaultWorkspace: defaultPVC})
	templateBytes := templateV2Spec.Bytes()
	newTemplateV2Spec, err := New(templateBytes, TemplateOptions{CacheDisabled: true, DefaultWorkspace: defaultPVC})
	assert.Nil(t, err)
	assert.Equal(t, templateV2Spec, newTemplateV2Spec)
}

// --- modelToPipelineJobRuntimeConfig tests ---

func TestModelToPipelineJobRuntimeConfig_Nil(t *testing.T) {
	result, err := modelToPipelineJobRuntimeConfig(nil)
	assert.Nil(t, err)
	assert.Nil(t, result)
}

func TestModelToPipelineJobRuntimeConfig_EmptyParams(t *testing.T) {
	rc := &model.RuntimeConfig{Parameters: "", PipelineRoot: "gs://bucket/root"}
	result, err := modelToPipelineJobRuntimeConfig(rc)
	assert.Nil(t, err)
	assert.NotNil(t, result)
	assert.Equal(t, "gs://bucket/root", result.GcsOutputDirectory)
	assert.Empty(t, result.ParameterValues)
}

func TestModelToPipelineJobRuntimeConfig_WithParams(t *testing.T) {
	rc := &model.RuntimeConfig{
		Parameters:   `{"param1":"hello","param2":"world"}`,
		PipelineRoot: "gs://my-bucket",
	}
	result, err := modelToPipelineJobRuntimeConfig(rc)
	assert.Nil(t, err)
	assert.NotNil(t, result)
	assert.Equal(t, "gs://my-bucket", result.GcsOutputDirectory)
	assert.Equal(t, "hello", result.ParameterValues["param1"].GetStringValue())
	assert.Equal(t, "world", result.ParameterValues["param2"].GetStringValue())
}

func TestModelToPipelineJobRuntimeConfig_InvalidJSON(t *testing.T) {
	rc := &model.RuntimeConfig{Parameters: "not json"}
	_, err := modelToPipelineJobRuntimeConfig(rc)
	assert.NotNil(t, err)
}

// --- StringMapToCRDParameters tests ---

func TestStringMapToCRDParameters_Empty(t *testing.T) {
	result, err := StringMapToCRDParameters("")
	assert.Nil(t, err)
	assert.Empty(t, result)
}

func TestStringMapToCRDParameters_ValidParams(t *testing.T) {
	result, err := StringMapToCRDParameters(`{"x":"hello","y":"world"}`)
	assert.Nil(t, err)
	assert.Len(t, result, 2)
	paramMap := make(map[string]string)
	for _, p := range result {
		paramMap[p.Name] = p.Value
	}
	assert.Equal(t, `"hello"`, paramMap["x"])
	assert.Equal(t, `"world"`, paramMap["y"])
}

func TestStringMapToCRDParameters_InvalidJSON(t *testing.T) {
	_, err := StringMapToCRDParameters("bad json")
	assert.NotNil(t, err)
}

// --- modelToCRDTrigger periodic schedule tests ---

func TestModelToCRDTrigger_Periodic(t *testing.T) {
	trigger := model.Trigger{
		PeriodicSchedule: model.PeriodicSchedule{
			PeriodicScheduleStartTimeInSec: util.Int64Pointer(100),
			PeriodicScheduleEndTimeInSec:   util.Int64Pointer(200),
			IntervalSecond:                 util.Int64Pointer(60),
		},
	}
	result, err := modelToCRDTrigger(trigger)
	assert.Nil(t, err)
	assert.Nil(t, result.CronSchedule)
	assert.NotNil(t, result.PeriodicSchedule)
	assert.Equal(t, int64(60), result.PeriodicSchedule.IntervalSecond)
	assert.Equal(t, time.Unix(100, 0), result.PeriodicSchedule.StartTime.Time)
	assert.Equal(t, time.Unix(200, 0), result.PeriodicSchedule.EndTime.Time)
}

func TestModelToCRDTrigger_Empty(t *testing.T) {
	trigger := model.Trigger{}
	result, err := modelToCRDTrigger(trigger)
	assert.Nil(t, err)
	assert.Nil(t, result.CronSchedule)
	assert.Nil(t, result.PeriodicSchedule)
}

// --- V2Spec simple method tests ---

func TestV2Spec_GetTemplateType(t *testing.T) {
	template := loadYaml(t, "testdata/hello_world.yaml")
	tmpl, err := NewV2SpecTemplate([]byte(template), TemplateOptions{})
	assert.Nil(t, err)
	assert.Equal(t, V2, tmpl.GetTemplateType())
}

func TestV2Spec_IsV2(t *testing.T) {
	template := loadYaml(t, "testdata/hello_world.yaml")
	tmpl, _ := NewV2SpecTemplate([]byte(template), TemplateOptions{})
	assert.True(t, tmpl.IsV2())
}

func TestV2Spec_V2PipelineName(t *testing.T) {
	template := loadYaml(t, "testdata/hello_world.yaml")
	tmpl, _ := NewV2SpecTemplate([]byte(template), TemplateOptions{})
	assert.Equal(t, "namespace/n1/pipeline/hello-world", tmpl.V2PipelineName())
}

func TestV2Spec_V2PipelineName_Nil(t *testing.T) {
	var tmpl *V2Spec
	assert.Empty(t, tmpl.V2PipelineName())
}

func TestV2Spec_OverrideV2PipelineName_WithNamespace(t *testing.T) {
	template := loadYaml(t, "testdata/hello_world.yaml")
	tmpl, _ := NewV2SpecTemplate([]byte(template), TemplateOptions{})
	tmpl.OverrideV2PipelineName("my-pipeline", "my-ns")
	assert.Equal(t, "namespace/my-ns/pipeline/my-pipeline", tmpl.V2PipelineName())
}

func TestV2Spec_OverrideV2PipelineName_WithoutNamespace(t *testing.T) {
	template := loadYaml(t, "testdata/hello_world.yaml")
	tmpl, _ := NewV2SpecTemplate([]byte(template), TemplateOptions{})
	tmpl.OverrideV2PipelineName("my-pipeline", "")
	assert.Equal(t, "pipeline/my-pipeline", tmpl.V2PipelineName())
}

func TestV2Spec_OverrideV2PipelineName_Nil(t *testing.T) {
	var tmpl *V2Spec
	tmpl.OverrideV2PipelineName("my-pipeline", "ns") // should not panic
}

func TestV2Spec_ParametersJSON(t *testing.T) {
	template := loadYaml(t, "testdata/hello_world.yaml")
	tmpl, _ := NewV2SpecTemplate([]byte(template), TemplateOptions{})
	result, err := tmpl.ParametersJSON()
	assert.Nil(t, err)
	assert.Equal(t, "[]", result)
}

func TestV2Spec_IsCacheDisabled(t *testing.T) {
	template := loadYaml(t, "testdata/hello_world.yaml")
	tmplEnabled, _ := NewV2SpecTemplate([]byte(template), TemplateOptions{CacheDisabled: false})
	assert.False(t, tmplEnabled.IsCacheDisabled())

	tmplDisabled, _ := NewV2SpecTemplate([]byte(template), TemplateOptions{CacheDisabled: true})
	assert.True(t, tmplDisabled.IsCacheDisabled())
}

func TestV2Spec_PipelineSpec(t *testing.T) {
	template := loadYaml(t, "testdata/hello_world.yaml")
	tmpl, _ := NewV2SpecTemplate([]byte(template), TemplateOptions{})
	assert.NotNil(t, tmpl.PipelineSpec())
	assert.Equal(t, "namespace/n1/pipeline/hello-world", tmpl.PipelineSpec().GetPipelineInfo().GetName())
}

func TestV2Spec_PlatformSpec_Nil(t *testing.T) {
	template := loadYaml(t, "testdata/hello_world.yaml")
	tmpl, _ := NewV2SpecTemplate([]byte(template), TemplateOptions{})
	assert.Nil(t, tmpl.PlatformSpec())
}

func TestV2Spec_PlatformSpec_Present(t *testing.T) {
	template := loadYaml(t, "testdata/pipeline_with_volume.yaml")
	tmpl, _ := NewV2SpecTemplate([]byte(template), TemplateOptions{})
	assert.NotNil(t, tmpl.PlatformSpec())
	_, hasKubernetes := tmpl.PlatformSpec().Platforms["kubernetes"]
	assert.True(t, hasKubernetes)
}

func TestV2Spec_Bytes_Nil(t *testing.T) {
	var tmpl *V2Spec
	assert.Nil(t, tmpl.Bytes())
}

// --- NewV2SpecTemplate validation tests ---

func TestNewV2SpecTemplate_EmptyInput(t *testing.T) {
	_, err := NewV2SpecTemplate([]byte(""), TemplateOptions{})
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "no pipeline spec is provided")
}

func TestNewV2SpecTemplate_InvalidYAML(t *testing.T) {
	_, err := NewV2SpecTemplate([]byte("not: [valid yaml"), TemplateOptions{})
	assert.NotNil(t, err)
}

// --- AddRuntimeMetadata tests ---

// --- New factory error test ---

func TestNew_UnknownFormat(t *testing.T) {
	_, err := New([]byte("not a valid template"), TemplateOptions{})
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "unknown template format")
}

// --- setDefaultServiceAccount tests ---

func TestSetDefaultServiceAccount_ExplicitAccount(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()
	wf := util.NewWorkflow(unmarshalWf(awfTemplate))
	setDefaultServiceAccount(wf, "my-sa")
	assert.Equal(t, "my-sa", wf.ServiceAccount())
}

func TestSetDefaultServiceAccount_EmptyFallsToConfig(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()
	wf := util.NewWorkflow(unmarshalWf(awfTemplate))
	setDefaultServiceAccount(wf, "")
	// When no SA is set on workflow and empty is passed, it falls back to config default.
	assert.Equal(t, common.DefaultPipelineRunnerServiceAccount, wf.ServiceAccount())
}

func TestSetDefaultServiceAccount_DefaultSAPreserved(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()
	wf := util.NewWorkflow(unmarshalWf(awfTemplate))
	setDefaultServiceAccount(wf, common.DefaultPipelineRunnerServiceAccount)
	assert.Equal(t, common.DefaultPipelineRunnerServiceAccount, wf.ServiceAccount())
}

func TestSetDefaultServiceAccount_WorkflowEmbeddedSAPreserved(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()
	wf := util.NewWorkflow(unmarshalWf(awfTemplate))
	wf.SetServiceAccount("custom-sa")
	setDefaultServiceAccount(wf, "")
	assert.Equal(t, "custom-sa", wf.ServiceAccount())
}

func TestSetDefaultServiceAccount_ConfiguredDefaultApplied(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()
	viper.Set(common.DefaultPipelineRunnerServiceAccountFlag, "my-custom-runner")
	defer viper.Set(common.DefaultPipelineRunnerServiceAccountFlag, "")
	wf := util.NewWorkflow(unmarshalWf(awfTemplate))
	setDefaultServiceAccount(wf, "")
	assert.Equal(t, "my-custom-runner", wf.ServiceAccount())
}

// --- validatePipelineJobInputs tests ---

func TestValidatePipelineJobInputs_RequiredParamMissing(t *testing.T) {
	template := loadYaml(t, "testdata/hello_world.yaml")
	tmpl, _ := NewV2SpecTemplate([]byte(template), TemplateOptions{})
	job := &pipelinespec.PipelineJob{}
	// hello_world has root input "y" (STRING), and it is required because it has
	// neither an optional flag nor a default value. With nil runtime config, this should error.
	err := tmpl.validatePipelineJobInputs(job)
	assert.NotNil(t, err)
}

func TestValidatePipelineJobInputs_CorrectType(t *testing.T) {
	template := loadYaml(t, "testdata/hello_world.yaml")
	tmpl, _ := NewV2SpecTemplate([]byte(template), TemplateOptions{})
	job := &pipelinespec.PipelineJob{
		RuntimeConfig: &pipelinespec.PipelineJob_RuntimeConfig{
			ParameterValues: map[string]*structpb.Value{
				"y": structpb.NewStringValue("hello"),
			},
		},
	}
	err := tmpl.validatePipelineJobInputs(job)
	assert.Nil(t, err)
}

func TestValidatePipelineJobInputs_WrongType(t *testing.T) {
	template := loadYaml(t, "testdata/hello_world.yaml")
	tmpl, _ := NewV2SpecTemplate([]byte(template), TemplateOptions{})
	job := &pipelinespec.PipelineJob{
		RuntimeConfig: &pipelinespec.PipelineJob_RuntimeConfig{
			ParameterValues: map[string]*structpb.Value{
				"y": structpb.NewNumberValue(42),
			},
		},
	}
	err := tmpl.validatePipelineJobInputs(job)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "requires type string")
}

func TestValidatePipelineJobInputs_ExtraParams(t *testing.T) {
	template := loadYaml(t, "testdata/hello_world.yaml")
	tmpl, _ := NewV2SpecTemplate([]byte(template), TemplateOptions{})
	job := &pipelinespec.PipelineJob{
		RuntimeConfig: &pipelinespec.PipelineJob_RuntimeConfig{
			ParameterValues: map[string]*structpb.Value{
				"y":     structpb.NewStringValue("hello"),
				"extra": structpb.NewStringValue("not expected"),
			},
		},
	}
	err := tmpl.validatePipelineJobInputs(job)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "not required by pipeline")
}

func TestValidatePipelineJobInputs_AllParameterTypes(t *testing.T) {
	// Build a V2Spec with multiple parameter types to cover all type-check branches.
	spec := &pipelinespec.PipelineSpec{
		PipelineInfo:  &pipelinespec.PipelineInfo{Name: "test-pipeline"},
		SchemaVersion: SCHEMA_VERSION_2_1_0,
		Root: &pipelinespec.ComponentSpec{
			InputDefinitions: &pipelinespec.ComponentInputsSpec{
				Parameters: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{
					"num":    {ParameterType: pipelinespec.ParameterType_NUMBER_DOUBLE},
					"flag":   {ParameterType: pipelinespec.ParameterType_BOOLEAN},
					"items":  {ParameterType: pipelinespec.ParameterType_LIST},
					"config": {ParameterType: pipelinespec.ParameterType_STRUCT},
				},
			},
		},
	}
	tmpl := &V2Spec{spec: spec}

	t.Run("all correct types", func(t *testing.T) {
		job := &pipelinespec.PipelineJob{
			RuntimeConfig: &pipelinespec.PipelineJob_RuntimeConfig{
				ParameterValues: map[string]*structpb.Value{
					"num":    structpb.NewNumberValue(3.14),
					"flag":   structpb.NewBoolValue(true),
					"items":  {Kind: &structpb.Value_ListValue{ListValue: &structpb.ListValue{}}},
					"config": {Kind: &structpb.Value_StructValue{StructValue: &structpb.Struct{}}},
				},
			},
		}
		assert.Nil(t, tmpl.validatePipelineJobInputs(job))
	})

	t.Run("number param gets string", func(t *testing.T) {
		job := &pipelinespec.PipelineJob{
			RuntimeConfig: &pipelinespec.PipelineJob_RuntimeConfig{
				ParameterValues: map[string]*structpb.Value{
					"num":    structpb.NewStringValue("not a number"),
					"flag":   structpb.NewBoolValue(true),
					"items":  {Kind: &structpb.Value_ListValue{ListValue: &structpb.ListValue{}}},
					"config": {Kind: &structpb.Value_StructValue{StructValue: &structpb.Struct{}}},
				},
			},
		}
		err := tmpl.validatePipelineJobInputs(job)
		assert.NotNil(t, err)
		assert.Contains(t, err.Error(), "requires type double or integer")
	})

	t.Run("bool param gets number", func(t *testing.T) {
		job := &pipelinespec.PipelineJob{
			RuntimeConfig: &pipelinespec.PipelineJob_RuntimeConfig{
				ParameterValues: map[string]*structpb.Value{
					"num":    structpb.NewNumberValue(1),
					"flag":   structpb.NewNumberValue(1),
					"items":  {Kind: &structpb.Value_ListValue{ListValue: &structpb.ListValue{}}},
					"config": {Kind: &structpb.Value_StructValue{StructValue: &structpb.Struct{}}},
				},
			},
		}
		err := tmpl.validatePipelineJobInputs(job)
		assert.NotNil(t, err)
		assert.Contains(t, err.Error(), "requires type bool")
	})

	t.Run("list param gets string", func(t *testing.T) {
		job := &pipelinespec.PipelineJob{
			RuntimeConfig: &pipelinespec.PipelineJob_RuntimeConfig{
				ParameterValues: map[string]*structpb.Value{
					"num":    structpb.NewNumberValue(1),
					"flag":   structpb.NewBoolValue(true),
					"items":  structpb.NewStringValue("not a list"),
					"config": {Kind: &structpb.Value_StructValue{StructValue: &structpb.Struct{}}},
				},
			},
		}
		err := tmpl.validatePipelineJobInputs(job)
		assert.NotNil(t, err)
		assert.Contains(t, err.Error(), "requires type list")
	})

	t.Run("struct param gets string", func(t *testing.T) {
		job := &pipelinespec.PipelineJob{
			RuntimeConfig: &pipelinespec.PipelineJob_RuntimeConfig{
				ParameterValues: map[string]*structpb.Value{
					"num":    structpb.NewNumberValue(1),
					"flag":   structpb.NewBoolValue(true),
					"items":  {Kind: &structpb.Value_ListValue{ListValue: &structpb.ListValue{}}},
					"config": structpb.NewStringValue("not a struct"),
				},
			},
		}
		err := tmpl.validatePipelineJobInputs(job)
		assert.NotNil(t, err)
		assert.Contains(t, err.Error(), "requires type struct")
	})
}

func TestValidatePipelineJobInputs_UnspecifiedType(t *testing.T) {
	spec := &pipelinespec.PipelineSpec{
		PipelineInfo:  &pipelinespec.PipelineInfo{Name: "test-pipeline"},
		SchemaVersion: SCHEMA_VERSION_2_1_0,
		Root: &pipelinespec.ComponentSpec{
			InputDefinitions: &pipelinespec.ComponentInputsSpec{
				Parameters: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{
					"bad": {ParameterType: pipelinespec.ParameterType_PARAMETER_TYPE_ENUM_UNSPECIFIED},
				},
			},
		},
	}
	tmpl := &V2Spec{spec: spec}
	job := &pipelinespec.PipelineJob{
		RuntimeConfig: &pipelinespec.PipelineJob_RuntimeConfig{
			ParameterValues: map[string]*structpb.Value{
				"bad": structpb.NewStringValue("anything"),
			},
		},
	}
	err := tmpl.validatePipelineJobInputs(job)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "has unspecified type")
}

func TestValidatePipelineJobInputs_TaskFinalStatus(t *testing.T) {
	spec := &pipelinespec.PipelineSpec{
		PipelineInfo:  &pipelinespec.PipelineInfo{Name: "test-pipeline"},
		SchemaVersion: SCHEMA_VERSION_2_1_0,
		Root: &pipelinespec.ComponentSpec{
			InputDefinitions: &pipelinespec.ComponentInputsSpec{
				Parameters: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{
					"status": {ParameterType: pipelinespec.ParameterType_TASK_FINAL_STATUS},
				},
			},
		},
	}
	tmpl := &V2Spec{spec: spec}
	job := &pipelinespec.PipelineJob{
		RuntimeConfig: &pipelinespec.PipelineJob_RuntimeConfig{
			ParameterValues: map[string]*structpb.Value{
				"status": structpb.NewStringValue("anything"),
			},
		},
	}
	err := tmpl.validatePipelineJobInputs(job)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "TASK_FINAL_STATUS")
}

func TestValidatePipelineJobInputs_OptionalParamNotProvided(t *testing.T) {
	spec := &pipelinespec.PipelineSpec{
		PipelineInfo:  &pipelinespec.PipelineInfo{Name: "test-pipeline"},
		SchemaVersion: SCHEMA_VERSION_2_1_0,
		Root: &pipelinespec.ComponentSpec{
			InputDefinitions: &pipelinespec.ComponentInputsSpec{
				Parameters: map[string]*pipelinespec.ComponentInputsSpec_ParameterSpec{
					"opt": {ParameterType: pipelinespec.ParameterType_STRING, IsOptional: true},
				},
			},
		},
	}
	tmpl := &V2Spec{spec: spec}
	job := &pipelinespec.PipelineJob{
		RuntimeConfig: &pipelinespec.PipelineJob_RuntimeConfig{
			ParameterValues: map[string]*structpb.Value{},
		},
	}
	err := tmpl.validatePipelineJobInputs(job)
	assert.Nil(t, err)
}

func TestValidatePipelineJobInputs_NoInputsNoParams(t *testing.T) {
	spec := &pipelinespec.PipelineSpec{
		PipelineInfo:  &pipelinespec.PipelineInfo{Name: "test-pipeline"},
		SchemaVersion: SCHEMA_VERSION_2_1_0,
		Root:          &pipelinespec.ComponentSpec{},
	}
	tmpl := &V2Spec{spec: spec}
	job := &pipelinespec.PipelineJob{}
	assert.Nil(t, tmpl.validatePipelineJobInputs(job))
}

// --- NewGenericScheduledWorkflow tests ---

func TestNewGenericScheduledWorkflow(t *testing.T) {
	modelJob := &model.Job{
		K8SName:        "my-job",
		Enabled:        true,
		MaxConcurrency: 3,
		NoCatchup:      false,
		ExperimentId:   "exp-1",
		PipelineSpec: model.PipelineSpec{
			PipelineId:   "pipe-1",
			PipelineName: "My Pipeline",
		},
		Trigger: model.Trigger{
			PeriodicSchedule: model.PeriodicSchedule{
				IntervalSecond: util.Int64Pointer(120),
			},
		},
	}
	swf, err := NewGenericScheduledWorkflow(modelJob)
	assert.Nil(t, err)
	assert.Equal(t, "kubeflow.org/v2beta1", swf.APIVersion)
	assert.Equal(t, "ScheduledWorkflow", swf.Kind)
	assert.Equal(t, "my-job", swf.GenerateName)
	assert.True(t, swf.Spec.Enabled)
	assert.Equal(t, int64(3), *swf.Spec.MaxConcurrency)
	assert.Equal(t, "exp-1", swf.Spec.ExperimentId)
	assert.Equal(t, "pipe-1", swf.Spec.PipelineId)
	assert.Empty(t, swf.Spec.PipelineName, "the job's PipelineName holds a version name or resource path")
	assert.NotNil(t, swf.Spec.PeriodicSchedule)
	assert.Equal(t, int64(120), swf.Spec.PeriodicSchedule.IntervalSecond)
}

func TestValidateJobInputs(t *testing.T) {
	proxy.InitializeConfigWithEmptyForTests()
	v2SpecHelloWorldYAML := loadYaml(t, "testdata/hello_world.yaml")
	v2Template, err := New([]byte(v2SpecHelloWorldYAML), TemplateOptions{})
	require.Nil(t, err)
	v2Spec := v2Template.(*V2Spec)

	tests := []struct {
		name      string
		params    string
		wantErr   bool
		errSubstr string
	}{
		{
			name:    "valid params",
			params:  `{"y": "world"}`,
			wantErr: false,
		},
		{
			name:      "missing required param y",
			params:    "",
			wantErr:   true,
			errSubstr: "y",
		},
		{
			name:    "invalid json in runtime config",
			params:  "not valid json",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			modelJob := &model.Job{
				PipelineSpec: model.PipelineSpec{
					PipelineSpecManifest: model.LargeText(v2SpecHelloWorldYAML),
					RuntimeConfig: model.RuntimeConfig{
						Parameters: model.LargeText(tt.params),
					},
				},
			}
			err := v2Spec.ValidateJobInputs(modelJob)
			if tt.wantErr {
				assert.NotNil(t, err)
				if tt.errSubstr != "" {
					assert.Contains(t, err.Error(), tt.errSubstr)
				}
			} else {
				assert.Nil(t, err)
			}
		})
	}
}

// The generated HTTP client sends zero date-time values for omitted bounds.
// Kubernetes serializes those metav1.Time values as null; API-side scheduling
// must interpret the stored bounds the same way as the controller.
func TestModelToCRDTriggerZeroBoundsMatchControllerSchedule(t *testing.T) {
	zero := (time.Time{}).Unix()
	for _, periodic := range []bool{true, false} {
		t.Run(fmt.Sprintf("periodic=%t", periodic), func(t *testing.T) {
			trigger := model.Trigger{}
			if periodic {
				trigger.PeriodicSchedule = model.PeriodicSchedule{PeriodicScheduleStartTimeInSec: &zero, PeriodicScheduleEndTimeInSec: &zero, IntervalSecond: util.Int64Pointer(60)}
			} else {
				trigger.CronSchedule = model.CronSchedule{CronScheduleStartTimeInSec: &zero, CronScheduleEndTimeInSec: &zero, Cron: util.StringPointer("* * * * *")}
			}
			swf, err := NewGenericScheduledWorkflow(&model.Job{K8SName: "unbounded", Enabled: true, MaxConcurrency: 1, NoCatchup: true, Trigger: trigger})
			require.NoError(t, err)
			swf.CreationTimestamp = metav1.NewTime(time.Unix(120, 0))
			encoded, err := json.Marshal(swf)
			require.NoError(t, err)
			controller := &scheduledworkflow.ScheduledWorkflow{}
			require.NoError(t, json.Unmarshal(encoded, controller))
			controllerTime, controllerDue := scheduleutil.NewScheduledWorkflow(controller).GetNextScheduledEpoch(0, 200, *time.UTC)
			require.True(t, controllerDue)
			apiTime, apiDue := scheduleutil.NewScheduledWorkflow(swf).GetNextScheduledEpoch(0, 200, *time.UTC)
			require.True(t, apiDue, "API authorization must allow the same tick as the controller")
			require.Equal(t, controllerTime, apiTime)
		})
	}
}

func TestModelToCRDScheduleTimePreservesNonzeroBounds(t *testing.T) {
	zero := (time.Time{}).Unix()
	require.Nil(t, modelToCRDScheduleTime(nil))
	require.Nil(t, modelToCRDScheduleTime(&zero))
	for _, epoch := range []int64{-1, 0, 1, 1800000000} {
		bound := modelToCRDScheduleTime(&epoch)
		require.NotNil(t, bound)
		require.Equal(t, epoch, bound.Unix())
	}
}
