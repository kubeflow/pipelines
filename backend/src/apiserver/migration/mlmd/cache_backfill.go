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

package mlmd

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	workflowapi "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	pb "github.com/kubeflow/pipelines/third_party/ml-metadata/go/ml_metadata"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"gorm.io/gorm"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
)

const cacheBackfillWindowSeconds int64 = 90 * 24 * 60 * 60
const cacheRunBatchSize = 100

type cacheRun struct {
	spec         string
	runtime      string
	importedFrom string
	parsed       *pipelinespec.PipelineSpec
	deployment   *pipelinespec.PipelineDeploymentConfig
	parseErr     error
	prepared     bool
}

func loadCacheRuns(ctx context.Context, db *gorm.DB, runIDs []string) (map[string]*cacheRun, error) {
	runs := make(map[string]*cacheRun, len(runIDs))
	if len(runIDs) == 0 {
		return runs, nil
	}
	hasImportedFrom, err := columnExists(ctx, db, "run_details", "ImportedFrom")
	if err != nil {
		return nil, err
	}
	importedFrom := "NULL"
	if hasImportedFrom {
		importedFrom = "ImportedFrom"
	}
	db = db.WithContext(ctx)
	query := "SELECT UUID, PipelineSpecManifest, RuntimeParameters, " + importedFrom + " FROM run_details WHERE UUID IN ?"
	for batch := range slices.Chunk(runIDs, cacheRunBatchSize) {
		if err := loadCacheRunBatch(db, query, batch, runs); err != nil {
			return nil, err
		}
	}
	return runs, nil
}

func loadCacheRunBatch(db *gorm.DB, query string, runIDs []string, runs map[string]*cacheRun) error {
	rows, err := db.Raw(query, runIDs).Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var spec, runtime, imported sql.NullString
		if err := rows.Scan(&id, &spec, &runtime, &imported); err != nil {
			return err
		}
		runs[id] = &cacheRun{spec: spec.String, runtime: runtime.String, importedFrom: imported.String}
	}
	return rows.Err()
}

type workflowManifestLoader func(runIDs []string, visit func(runID, manifest string)) error

// visit consumes one manifest before the next SQL row is read.
func loadWorkflowManifests(ctx context.Context, db *gorm.DB, runIDs []string, visit func(string, string)) error {
	rows, err := db.WithContext(ctx).Raw("SELECT UUID, WorkflowRuntimeManifest FROM run_details WHERE UUID IN ?", runIDs).Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var manifest sql.NullString
		if err := rows.Scan(&id, &manifest); err != nil {
			return err
		}
		visit(id, manifest.String)
	}
	return rows.Err()
}

// cacheCutoff persists the migration start after preflight under the advisory
// lock. A resumed migration uses the original eligibility window.
func cacheCutoff(ctx context.Context, db *gorm.DB, startedAt int64) (int64, error) {
	db = db.WithContext(ctx)
	if err := db.Exec("CREATE TABLE IF NOT EXISTS mlmd_migration_state (ID tinyint NOT NULL PRIMARY KEY, CacheCutoffInSec bigint NOT NULL) ENGINE=InnoDB").Error; err != nil {
		return 0, err
	}
	if err := db.Exec("INSERT IGNORE INTO mlmd_migration_state (ID, CacheCutoffInSec) VALUES (1, ?)", startedAt).Error; err != nil {
		return 0, err
	}
	return readCacheCutoff(ctx, db)
}

func readCacheCutoff(ctx context.Context, db *gorm.DB) (int64, error) {
	var cutoff int64
	if err := db.WithContext(ctx).Raw("SELECT CacheCutoffInSec FROM mlmd_migration_state WHERE ID=1").Row().Scan(&cutoff); err != nil {
		return 0, err
	}
	return cutoff, nil
}

func decodeLegacyParameters(value *pb.Value) (map[string]*structpb.Value, error) {
	if value == nil {
		return nil, fmt.Errorf("resolved execution inputs are absent")
	}
	if value.GetStructValue() != nil {
		return value.GetStructValue().GetFields(), nil
	}
	encoded, found := strings.CutPrefix(value.GetStringValue(), "mlmd-struct::")
	if !found {
		return nil, fmt.Errorf("resolved execution inputs have an unknown encoding")
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("decode resolved execution inputs: %w", err)
	}
	decoded := &structpb.Struct{}
	if err := proto.Unmarshal(data, decoded); err != nil {
		return nil, fmt.Errorf("parse resolved execution inputs: %w", err)
	}
	return decoded.GetFields(), nil
}

func parseCacheSpec(source string) (*pipelinespec.PipelineSpec, *pipelinespec.PipelineDeploymentConfig, error) {
	if source == "" {
		return nil, nil, fmt.Errorf("saved pipeline spec is absent")
	}
	data, err := yaml.YAMLToJSON([]byte(source))
	if err != nil {
		return nil, nil, fmt.Errorf("decode saved pipeline spec: %w", err)
	}
	spec := &pipelinespec.PipelineSpec{}
	if err := protojson.Unmarshal(data, spec); err != nil {
		return nil, nil, fmt.Errorf("parse saved pipeline spec: %w", err)
	}
	deployment := &pipelinespec.PipelineDeploymentConfig{}
	encoded, err := protojson.Marshal(spec.GetDeploymentSpec())
	if err != nil {
		return nil, nil, err
	}
	if err := protojson.Unmarshal(encoded, deployment); err != nil {
		return nil, nil, fmt.Errorf("parse deployment spec: %w", err)
	}
	return spec, deployment, nil
}

func (run *cacheRun) prepare() {
	if !run.prepared {
		run.parsed, run.deployment, run.parseErr = parseCacheSpec(run.spec)
		run.prepared = true
	}
}

type driverEvidence struct {
	publishLogs   *bool
	driverConfigs map[int64][]*string
}

// Cache-key inputs must come from the driver that launched this execution.
func readDriverEvidence(manifest string) driverEvidence {
	if manifest == "" {
		return driverEvidence{}
	}
	workflow, err := util.NewWorkflowFromBytes([]byte(manifest))
	if err != nil {
		return driverEvidence{}
	}
	evidence := driverEvidence{}
	for _, template := range workflow.Spec.Templates {
		if template.Name != "system-container-driver" || template.Container == nil {
			continue
		}
		if evidence.publishLogs != nil {
			return driverEvidence{}
		}
		value, ok := uniqueFlagValue(template.Container.Args, "--publish_logs")
		if !ok || (value != "true" && value != "false") {
			return driverEvidence{}
		}
		publish := value == "true"
		evidence.publishLogs = &publish
	}
	if evidence.publishLogs == nil {
		return driverEvidence{}
	}
	evidence.driverConfigs = map[int64][]*string{}
	for _, node := range workflow.Status.Nodes {
		if node.TemplateName != "system-container-driver" || node.Type != workflowapi.NodeTypePod ||
			node.Phase != workflowapi.NodeSucceeded || node.Inputs == nil || node.Outputs == nil {
			continue
		}
		var patch corev1.PodSpec
		patchFound := false
		for _, param := range node.Outputs.Parameters {
			if param.Name == "pod-spec-patch" && param.Value != nil {
				if patchFound || json.Unmarshal([]byte(param.Value.String()), &patch) != nil {
					patch = corev1.PodSpec{}
					break
				}
				patchFound = true
			}
		}
		var main *corev1.Container
		for _, container := range patch.Containers {
			if container.Name == "main" {
				if main != nil {
					main = nil
					break
				}
				main = &container
			}
		}
		if main == nil {
			continue
		}
		end := slices.Index(main.Command, "--")
		if end < 1 || main.Command[0] != "/kfp-launcher/launch" {
			continue
		}
		value, ok := uniqueFlagValue(main.Command[1:end], "--execution_id")
		id, err := strconv.ParseInt(value, 10, 64)
		if !ok || err != nil || id <= 0 || strconv.FormatInt(id, 10) != value {
			continue
		}
		var config *string
		for _, param := range node.Inputs.Parameters {
			if param.Name == "kubernetes-config" && param.Value != nil {
				if config != nil {
					config = nil
					break
				}
				value := param.Value.String()
				config = &value
			}
		}
		evidence.driverConfigs[id] = append(evidence.driverConfigs[id], config)
	}
	return evidence
}

func uniqueFlagValue(args []string, flag string) (string, bool) {
	index := slices.Index(args, flag)
	if index < 0 || index+1 >= len(args) || slices.Contains(args[index+1:], flag) {
		return "", false
	}
	return args[index+1], true
}

func verifiedNoPVCMounts(config *string) bool {
	if config == nil {
		return false
	}
	if *config == "" {
		return true
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(*config), &fields) != nil || fields == nil {
		return false
	}
	camel, hasCamel := fields["pvcMount"]
	snake, hasSnake := fields["pvc_mount"]
	if hasCamel && hasSnake {
		return false
	}
	if hasSnake {
		camel = snake
	} else if !hasCamel {
		return true
	}
	var mounts []json.RawMessage
	return json.Unmarshal(camel, &mounts) == nil && len(mounts) == 0
}

type cacheLineage struct {
	links           map[string][]model.ArtifactTask
	sourceArtifacts map[string]*pb.Artifact
}

// hasOutput verifies that the native output can be resolved unambiguously.
func (lineage cacheLineage) hasOutput(taskID, key string) bool {
	artifactID := ""
	for _, link := range lineage.links[taskID] {
		if link.ArtifactKey != key || (link.Type != model.IOType(apiv2.IOType_OUTPUT) && link.Type != model.IOType(apiv2.IOType_ITERATOR_OUTPUT)) {
			continue
		}
		if artifactID != "" && artifactID != link.ArtifactID {
			return false
		}
		artifactID = link.ArtifactID
	}
	return artifactID != ""
}

type cacheProducer struct {
	execution *pb.Execution
	task      *model.Task
}

type cacheFingerprintInputs struct {
	cacheProducer
	container         *pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec
	outputDefinitions *pipelinespec.ComponentOutputsSpec
	legacy            *pipelinespec.ExecutorInput
	native            *pipelinespec.ExecutorInput
}

func prepareCacheFingerprint(producer cacheProducer, run *cacheRun, binding taskBinding, lineage cacheLineage) (*cacheFingerprintInputs, error) {
	execution, task := producer.execution, producer.task
	if binding.task == nil || binding.component == nil {
		return nil, fmt.Errorf("task has no verified binding in its owning DAG")
	}
	if binding.task.GetCachingOptions().GetCacheKey() != "" {
		return nil, fmt.Errorf("custom cache key used a pipeline-scoped legacy lookup but native lookup is namespace-scoped")
	}
	if !binding.task.GetCachingOptions().GetEnableCache() {
		return nil, fmt.Errorf("saved task does not enable caching")
	}
	container := run.deployment.GetExecutors()[binding.component.GetExecutorLabel()].GetContainer()
	if container == nil || task.Type != model.TaskType(apiv2.PipelineTask_RUNTIME) {
		return nil, fmt.Errorf("saved container spec is absent")
	}
	parameters, err := decodeLegacyParameters(execution.GetCustomProperties()["inputs"])
	if err != nil {
		return nil, err
	}
	for _, param := range parameters {
		if value := param.GetStringValue(); strings.Contains(value, "/kfp-workspace") || strings.Contains(value, "{{$.workspace_path}}") {
			return nil, fmt.Errorf("workspace driver inputs are unverified")
		}
	}
	legacyArtifacts := map[string]*pipelinespec.ArtifactList{}
	nativeArtifacts := map[string]*pipelinespec.ArtifactList{}
	for _, link := range lineage.links[task.UUID] {
		if link.Type != model.IOType(apiv2.IOType_TASK_OUTPUT_INPUT) && link.Type != model.IOType(apiv2.IOType_COMPONENT_INPUT) {
			continue
		}
		source := lineage.sourceArtifacts[link.ArtifactID]
		_, workspace := source.GetCustomProperties()["_kfp_workspace"]
		if legacyArtifacts[link.ArtifactKey] != nil || source == nil || workspace {
			return nil, fmt.Errorf("input artifact %q has unverified lineage", link.ArtifactKey)
		}
		legacyArtifacts[link.ArtifactKey] = &pipelinespec.ArtifactList{Artifacts: []*pipelinespec.RuntimeArtifact{{Name: strconv.FormatInt(source.GetId(), 10)}}}
		nativeArtifacts[link.ArtifactKey] = &pipelinespec.ArtifactList{Artifacts: []*pipelinespec.RuntimeArtifact{{ArtifactId: link.ArtifactID}}}
	}
	for name := range binding.task.GetInputs().GetArtifacts() {
		if !binding.component.GetInputDefinitions().GetArtifacts()[name].GetIsOptional() && legacyArtifacts[name] == nil {
			return nil, fmt.Errorf("required input artifact %q has no migrated lineage", name)
		}
	}
	outputs := &pipelinespec.ExecutorInput_Outputs{
		Parameters: map[string]*pipelinespec.ExecutorInput_OutputParameter{},
		Artifacts:  map[string]*pipelinespec.ArtifactList{},
	}
	outputDefinitions := binding.component.GetOutputDefinitions()
	if len(outputDefinitions.GetParameters()) > 0 {
		captured, err := decodeLegacyParameters(execution.GetCustomProperties()["outputs"])
		if err != nil {
			return nil, fmt.Errorf("captured outputs are unavailable: %w", err)
		}
		for name := range outputDefinitions.GetParameters() {
			if _, found := captured[name]; !found {
				return nil, fmt.Errorf("captured output parameter %q is absent", name)
			}
			outputs.Parameters[name] = &pipelinespec.ExecutorInput_OutputParameter{}
		}
	}
	for name, artifact := range outputDefinitions.GetArtifacts() {
		if !lineage.hasOutput(task.UUID, name) {
			return nil, fmt.Errorf("captured output artifact %q has no unambiguous migrated lineage", name)
		}
		outputs.Artifacts[name] = &pipelinespec.ArtifactList{Artifacts: []*pipelinespec.RuntimeArtifact{{
			Name: name, Type: artifact.GetArtifactType(), Metadata: artifact.GetMetadata(),
		}}}
	}
	return &cacheFingerprintInputs{
		cacheProducer:     producer,
		container:         container,
		outputDefinitions: outputDefinitions,
		legacy: &pipelinespec.ExecutorInput{
			Inputs:  &pipelinespec.ExecutorInput_Inputs{ParameterValues: parameters, Artifacts: legacyArtifacts},
			Outputs: outputs,
		},
		native: &pipelinespec.ExecutorInput{
			Inputs:  &pipelinespec.ExecutorInput_Inputs{ParameterValues: parameters, Artifacts: nativeArtifacts},
			Outputs: outputs,
		},
	}, nil
}

func (inputs *cacheFingerprintInputs) nativeKey(pipelineName string, evidence driverEvidence, lineage cacheLineage) (string, error) {
	configs := evidence.driverConfigs[inputs.execution.GetId()]
	if evidence.publishLogs == nil || len(configs) == 0 {
		return "", fmt.Errorf("saved driver configuration is unverified")
	}
	for _, config := range configs {
		if !verifiedNoPVCMounts(config) {
			return "", fmt.Errorf("saved Kubernetes driver configuration cannot verify PVC inputs")
		}
	}
	if *evidence.publishLogs {
		if !lineage.hasOutput(inputs.task.UUID, "executor-logs") {
			return "", fmt.Errorf("captured output artifact executor-logs has no unambiguous migrated lineage")
		}
		// Legacy and native inputs share the reconstructed output definitions.
		inputs.legacy.Outputs.Artifacts["executor-logs"] = &pipelinespec.ArtifactList{Artifacts: []*pipelinespec.RuntimeArtifact{{
			Name: "executor-logs", Type: &pipelinespec.ArtifactTypeSchema{Kind: &pipelinespec.ArtifactTypeSchema_SchemaTitle{SchemaTitle: "system.Artifact"}},
		}}}
	}
	key, matched, err := VerifyCacheFingerprint(propertyString(inputs.execution.GetCustomProperties(), "cache_fingerprint"),
		pipelineName, inputs.legacy, inputs.native, inputs.outputDefinitions, inputs.container, nil, nil)
	if err != nil {
		return "", err
	}
	if !matched {
		return "", fmt.Errorf("reconstructed inputs do not reproduce source fingerprint")
	}
	return key, nil
}

func backfillNativeCacheKeys(plan *Plan, snapshot *Snapshot, legacy map[int64]LegacyTask, runs map[string]*cacheRun, cutoff int64, loadManifests workflowManifestLoader) (int, error) {
	byTask := map[string]*model.Task{}
	lineage := cacheLineage{
		links:           map[string][]model.ArtifactTask{},
		sourceArtifacts: map[string]*pb.Artifact{},
	}
	for _, artifact := range snapshot.Artifacts {
		lineage.sourceArtifacts[ArtifactUUID(artifact.GetId())] = artifact
	}
	for _, link := range plan.Links {
		lineage.links[link.TaskID] = append(lineage.links[link.TaskID], link)
	}
	for index := range plan.Tasks {
		task := &plan.Tasks[index]
		byTask[task.UUID] = task
	}
	producersByRun := map[string][]cacheProducer{}
	for _, execution := range snapshot.Executions {
		props := execution.GetCustomProperties()
		fingerprint := propertyString(props, "cache_fingerprint")
		if execution.GetLastKnownState() != pb.Execution_COMPLETE || fingerprint == "" ||
			propertyString(props, "cached_execution_id") != "" || props["cached_execution_id"].GetIntValue() != 0 {
			continue
		}
		id := execution.GetId()
		task := byTask[ExecutionUUID(id)]
		if task == nil || task.State != model.TaskStatus(apiv2.PipelineTask_SUCCEEDED) {
			continue
		}
		source, found := legacy[id]
		if !found || source.RunUUID != task.RunUUID || source.Namespace != task.Namespace {
			cacheSkip(plan, id, "legacy cache row does not belong to the producer run and namespace")
			continue
		}
		if source.Fingerprint != fingerprint {
			cacheSkip(plan, id, "legacy cache row does not verify the captured fingerprint")
			continue
		}
		created := source.CreatedAtInSec
		if created <= 0 {
			cacheSkip(plan, id, "original cache entry creation time is absent")
			continue
		}
		if cutoff == 0 || created > cutoff || created < cutoff-cacheBackfillWindowSeconds {
			continue
		}
		run := runs[task.RunUUID]
		if run == nil {
			cacheSkip(plan, id, "saved run is absent")
			continue
		}
		if run.importedFrom != "" {
			cacheSkip(plan, id, "native cache lookup excludes imported runs")
			continue
		}
		run.prepare()
		if run.parseErr != nil {
			cacheSkip(plan, id, run.parseErr.Error())
			continue
		}
		pipelineName := run.parsed.GetPipelineInfo().GetName()
		if pipelineName == "" || source.PipelineName != "pipeline/"+pipelineName {
			cacheSkip(plan, id, "legacy cache row does not verify the producer pipeline")
			continue
		}
		if plan.unverifiedInputs[task.UUID] {
			cacheSkip(plan, id, "captured artifact inputs have unverified lineage")
			continue
		}
		if plan.unverifiedOutputs[task.UUID] {
			cacheSkip(plan, id, "captured artifact outputs have unverified lineage")
			continue
		}
		producersByRun[task.RunUUID] = append(producersByRun[task.RunUUID], cacheProducer{execution, task})
	}

	backfilled := 0
	bindingFor := taskBindingResolver(byTask)
	for batch := range slices.Chunk(slices.Sorted(maps.Keys(producersByRun)), cacheRunBatchSize) {
		prepared := make(map[string][]*cacheFingerprintInputs, len(batch))
		runIDs := make([]string, 0, len(batch))
		for _, runID := range batch {
			run := runs[runID]
			for _, producer := range producersByRun[runID] {
				inputs, err := prepareCacheFingerprint(producer, run, bindingFor(producer.task, run.parsed), lineage)
				if err != nil {
					cacheSkip(plan, producer.execution.GetId(), err.Error())
					continue
				}
				prepared[runID] = append(prepared[runID], inputs)
			}
			if len(prepared[runID]) > 0 {
				runIDs = append(runIDs, runID)
			}
		}
		if len(runIDs) == 0 {
			continue
		}
		err := loadManifests(runIDs, func(runID, manifest string) {
			evidence := readDriverEvidence(manifest)
			pipelineName := runs[runID].parsed.GetPipelineInfo().GetName()
			for _, inputs := range prepared[runID] {
				key, err := inputs.nativeKey(pipelineName, evidence, lineage)
				if err != nil {
					cacheSkip(plan, inputs.execution.GetId(), err.Error())
					continue
				}
				inputs.task.Fingerprint = key
				backfilled++
			}
			delete(prepared, runID)
		})
		if err != nil {
			return 0, fmt.Errorf("read saved Workflows for cache verification: %w", err)
		}
		for _, producers := range prepared {
			for _, inputs := range producers {
				cacheSkip(plan, inputs.execution.GetId(), "saved driver configuration is unverified")
			}
		}
	}
	return backfilled, nil
}

func cacheSkip(plan *Plan, id int64, reason string) {
	plan.Skipped = append(plan.Skipped, Skip{Kind: "cache_key", ID: id, Reason: reason})
}

func writeNativeCacheKeys(ctx context.Context, db *gorm.DB, tasks []model.Task) (int, error) {
	written := 0
	for start := 0; start < len(tasks); start += 100 {
		batch := tasks[start:min(start+100, len(tasks))]
		batchWritten := 0
		if err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			for _, task := range batch {
				if task.Fingerprint == "" {
					continue
				}
				result := tx.Exec("UPDATE tasks SET Fingerprint=? WHERE UUID=? AND Fingerprint=''", task.Fingerprint, task.UUID)
				if result.Error != nil {
					return result.Error
				}
				batchWritten += int(result.RowsAffected)
			}
			return verifyNativeCacheKeys(tx, batch)
		}); err != nil {
			return written, err
		}
		written += batchWritten
	}
	return written, nil
}

func verifyNativeCacheKeys(tx *gorm.DB, tasks []model.Task) error {
	ids := make([]string, 0, len(tasks))
	expected := make(map[string]string, len(tasks))
	for _, task := range tasks {
		ids = append(ids, task.UUID)
		expected[task.UUID] = task.Fingerprint
	}
	rows, err := tx.Raw("SELECT UUID, Fingerprint FROM tasks WHERE UUID IN ?", ids).Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, fingerprint string
		if err := rows.Scan(&id, &fingerprint); err != nil {
			return err
		}
		if fingerprint != expected[id] {
			return fmt.Errorf("task %s has conflicting native fingerprint: expected %q, found %q", id, expected[id], fingerprint)
		}
		delete(expected, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for id := range expected {
		return fmt.Errorf("task %s is missing during native fingerprint validation", id)
	}
	return nil
}
