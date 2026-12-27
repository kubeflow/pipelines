package component

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"path"
	"strings"

	"github.com/golang/glog"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
	"k8s.io/client-go/kubernetes"

	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	apiV2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/kubeflow/pipelines/backend/src/v2/apiclient/kfpapi"
	"github.com/kubeflow/pipelines/backend/src/v2/client_manager"
	"github.com/kubeflow/pipelines/backend/src/v2/config"
	"gocloud.dev/blob"
)

type ImportLauncher struct {
	opts              LauncherV2Options
	clientManager     client_manager.ClientManagerInterface
	objectStore       ObjectStoreClientInterface
	openedBucketCache map[string]*blob.Bucket
	launcherConfig    *config.Config
}

func NewImporterLauncher(
	launcherV2Opts *LauncherV2Options,
	clientManager client_manager.ClientManagerInterface,
) (l *ImportLauncher, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("failed to create importer launcher: %w", err)
		}
	}()
	err = launcherV2Opts.validate()
	if err != nil {
		return nil, err
	}
	launcher := &ImportLauncher{
		opts:              *launcherV2Opts,
		clientManager:     clientManager,
		openedBucketCache: make(map[string]*blob.Bucket),
	}
	launcher.objectStore = NewObjectStoreClient(launcher)
	return launcher, nil
}

func (l *ImportLauncher) Execute(ctx context.Context) (executionErr error) {
	defer func() {
		if executionErr != nil {
			executionErr = fmt.Errorf("failed to execute importer component: %w", executionErr)
		}
	}()

	// Close any open buckets in the cache
	defer func() {
		for _, bucket := range l.openedBucketCache {
			_ = bucket.Close()
		}
	}()

	// Fetch Launcher config
	launcherConfig, executionErr := config.LoadLauncherConfig(ctx, l.clientManager.K8sClient(), l.opts.Namespace)
	if executionErr != nil {
		return fmt.Errorf("failed to get launcher configmap: %w", executionErr)
	}
	l.launcherConfig = launcherConfig

	kfpAPI := l.clientManager.KFPAPIClient()

	downloadToWorkspace := l.opts.ImporterSpec.GetDownloadToWorkspace()

	// Create the task, we will continue to update this as needed.
	parentTaskID := l.opts.ParentTask.GetTaskId()
	typeAttributes := &apiV2.PipelineTask_TypeAttributes{
		DownloadToWorkspace: util.BoolPointer(downloadToWorkspace),
	}
	if l.opts.IterationIndex != nil {
		typeAttributes.IterationIndex = l.opts.IterationIndex
	}
	attemptPods := []*apiV2.PipelineTask_TaskPod{
		{
			Name: l.opts.PodName,
			Uid:  l.opts.PodUID,
			Type: apiV2.PipelineTask_EXECUTOR,
		},
	}
	createdTask, executionErr := kfpAPI.CreateTask(ctx, &apiV2.CreateTaskRequest{
		RunId: l.opts.Run.RunId,
		Task: &apiV2.PipelineTask{
			// Name is the canonical DAG task key; DisplayName is the user-facing TaskInfo name.
			Name:           l.opts.ScopePath.GetLast().GetTaskName(),
			DisplayName:    l.opts.TaskSpec.GetTaskInfo().GetName(),
			RunId:          l.opts.Run.RunId,
			ParentTaskId:   &parentTaskID,
			Type:           apiV2.PipelineTask_IMPORTER,
			State:          apiV2.PipelineTask_RUNNING,
			ScopePath:      l.opts.ScopePath.DotNotation(),
			CreateTime:     timestamppb.Now(),
			TypeAttributes: typeAttributes,
			Pods:           attemptPods,
		},
	})
	if executionErr != nil {
		return executionErr
	}
	if createdTask == nil {
		return fmt.Errorf("failed to create task for importer execution")
	}

	// Register terminalization immediately after create so any later failure
	// (including attempt-local pod UpdateTask) still marks the leaf FAILED and
	// propagates status to ancestors.
	defer func() {
		if createdTask == nil {
			return
		}
		if executionErr != nil {
			createdTask.State = apiV2.PipelineTask_FAILED
			createdTask.StatusMetadata = &apiV2.PipelineTask_StatusMetadata{
				Message: executionErr.Error(),
			}
		} else {
			createdTask.State = apiV2.PipelineTask_SUCCEEDED
		}
		createdTask.EndTime = timestamppb.Now()
		_, updateErr := kfpAPI.UpdateTask(ctx, &apiV2.UpdateTaskRequest{
			TaskId: createdTask.TaskId,
			Task:   createdTask,
			RunId:  createdTask.GetRunId(),
		})
		if updateErr != nil {
			glog.Errorf("failed to update task: %v", updateErr)
			executionErr = errors.Join(executionErr, fmt.Errorf("failed to update task: %w", updateErr))
			return
		}
		l.opts.Task = createdTask

		propagateStatuses := func() error {
			fullView := apiV2.GetRunRequest_FULL
			refreshedRun, getRunErr := l.clientManager.KFPAPIClient().GetRun(ctx, &apiV2.GetRunRequest{
				RunId: l.opts.Run.GetRunId(),
				View:  &fullView,
			})
			if getRunErr != nil {
				return fmt.Errorf("failed to refresh run: %w", getRunErr)
			}
			l.opts.Run = refreshedRun
			if updateStatusErr := l.clientManager.KFPAPIClient().UpdateStatuses(ctx, l.opts.Run, l.opts.PipelineSpec, l.opts.Task); updateStatusErr != nil {
				return fmt.Errorf("failed to update statuses: %w", updateStatusErr)
			}
			return nil
		}

		// Always propagate definitive terminal importer state, including ordinary
		// execution failures. Skipping this leaves parents RUNNING indefinitely.
		if propErr := propagateStatuses(); propErr != nil {
			glog.Errorf("failed to propagate importer statuses: %v", propErr)
			if executionErr == nil {
				// Post-success finalization failed: reconcile leaf to FAILED, then
				// attempt another propagation so ancestors see the corrected state.
				executionErr = l.persistFailedImporterAfterFinalizationError(ctx, kfpAPI, createdTask, propErr)
				l.opts.Task = createdTask
				if secondPropErr := propagateStatuses(); secondPropErr != nil {
					glog.Errorf("failed to propagate reconciled importer failure: %v", secondPropErr)
					executionErr = errors.Join(executionErr, secondPropErr)
				}
			} else {
				executionErr = errors.Join(executionErr, propErr)
			}
		}
	}()

	// CreateTask may return an existing retry row with cleared Pods; re-apply
	// this attempt's pod identity.
	createdTask.Pods = attemptPods
	// After an automatic retry the row still holds the failed attempt's state. Register this
	// attempt as RUNNING together with its pod, or its final SUCCEEDED update would look like a
	// change to the failed attempt and be rejected.
	if createdTask.GetState() == apiV2.PipelineTask_FAILED {
		createdTask.State = apiV2.PipelineTask_RUNNING
		createdTask.EndTime = nil
		// The failure message belongs to the failed attempt. Custom properties are kept.
		if createdTask.StatusMetadata != nil {
			createdTask.StatusMetadata.Message = ""
		}
	}
	updatedTask, updatePodsErr := kfpAPI.UpdateTask(ctx, &apiV2.UpdateTaskRequest{
		TaskId: createdTask.GetTaskId(),
		Task:   createdTask,
		RunId:  createdTask.GetRunId(),
	})
	if updatePodsErr != nil {
		executionErr = fmt.Errorf("failed to update importer attempt-local pods after create: %w", updatePodsErr)
		return executionErr
	}
	createdTask = updatedTask
	l.opts.Task = createdTask

	if createdTask.Outputs == nil {
		createdTask.Outputs = &apiV2.PipelineTask_InputOutputs{
			Artifacts: make([]*apiV2.PipelineTask_InputOutputs_IOArtifact, 0),
		}
	} else if createdTask.Outputs.Artifacts == nil {
		createdTask.Outputs.Artifacts = make([]*apiV2.PipelineTask_InputOutputs_IOArtifact, 0)
	}

	// Handle artifact creation and links to Importer Task
	artifactToImport, executionErr := l.ImportSpecToArtifact()
	if executionErr != nil {
		return executionErr
	}

	// Get the output artifact name from the component spec.
	artifactOutputKey, executionErr := l.getArtifactOutputKey()
	if executionErr != nil {
		return executionErr
	}

	// CreateArtifactWith reuse_if_exists=true atomically finds-or-creates by stable
	// identity so concurrent reimport=false importers cannot permanently duplicate rows.
	// reimport=true leaves reuse_if_exists=false and always inserts a new artifact.
	outputIO := &apiV2.PipelineTask_InputOutputs_IOArtifact{
		ArtifactKey: artifactOutputKey,
		Type:        apiV2.IOType_OUTPUT,
		Producer: &apiV2.IOProducer{
			// Producer TaskName must be the canonical DAG task key, not DisplayName.
			TaskName: createdTask.GetName(),
		},
	}
	if l.opts.IterationIndex != nil {
		outputIO.Type = apiV2.IOType_ITERATOR_OUTPUT
		outputIO.Producer.Iteration = l.opts.IterationIndex
	}
	glog.Infof("Creating artifact for importer task %s (reimport=%v)", l.opts.TaskSpec.GetTaskInfo().GetName(), l.opts.ImporterSpec.GetReimport())
	createdArtifact, executionErr := kfpAPI.CreateArtifact(ctx, &apiV2.CreateArtifactRequest{
		Artifact:       artifactToImport,
		RunId:          l.opts.Run.RunId,
		TaskId:         createdTask.TaskId,
		ProducerKey:    artifactOutputKey,
		IterationIndex: l.opts.IterationIndex,
		ReuseIfExists:  !l.opts.ImporterSpec.GetReimport(),
	})
	if executionErr != nil {
		return executionErr
	}
	outputIO.Artifacts = []*apiV2.Artifact{createdArtifact}

	createdTask.Outputs = &apiV2.PipelineTask_InputOutputs{
		Artifacts: []*apiV2.PipelineTask_InputOutputs_IOArtifact{outputIO},
	}
	l.opts.Task = createdTask
	if executionErr = PropagateOutputsUpDAGForTask(ctx, OutputPropagationOptions{
		Run:          l.opts.Run,
		Task:         l.opts.Task,
		ParentTask:   l.opts.ParentTask,
		ScopePath:    l.opts.ScopePath,
		PipelineSpec: l.opts.PipelineSpec,
	}, l.clientManager); executionErr != nil {
		return executionErr
	}

	return nil
}

// persistFailedImporterAfterFinalizationError forces the importer task to FAILED
// after a post-success finalization step fails so callers do not leave SUCCEEDED
// state persisted when GetRun/UpdateStatuses cannot complete.
func (l *ImportLauncher) persistFailedImporterAfterFinalizationError(
	ctx context.Context,
	kfpAPI kfpapi.API,
	task *apiV2.PipelineTask,
	finalizationErr error,
) error {
	task.State = apiV2.PipelineTask_FAILED
	task.StatusMetadata = &apiV2.PipelineTask_StatusMetadata{
		Message: finalizationErr.Error(),
	}
	_, updateTaskErr := kfpAPI.UpdateTask(ctx, &apiV2.UpdateTaskRequest{
		TaskId: task.GetTaskId(),
		Task:   task,
		RunId:  task.GetRunId(),
	})
	if updateTaskErr != nil {
		return errors.Join(finalizationErr, fmt.Errorf("failed to persist importer task after finalization failure: %w", updateTaskErr))
	}
	return finalizationErr
}

func (l *ImportLauncher) ImportSpecToArtifact() (artifact *apiV2.Artifact, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("failed to create Artifact from ImporterSpec: %w", err)
		}
	}()

	importerSpec := l.opts.ImporterSpec
	artifactType, schemaTitleForMetadata, err := inferArtifactType(importerSpec.GetTypeSchema())
	if err != nil {
		return nil, fmt.Errorf("failed to get schemaType from importer spec: %w", err)
	}
	// Resolve artifact URI. Can be one of two sources:
	// 1) Constant
	// 2) Runtime Parameter
	// TODO(Humair): The logic here is very similar to how InputParameters are resolved in the driver's resolver package.
	// We should consolidate this logic.
	var artifactUri string
	switch {
	case importerSpec.GetArtifactUri().GetConstant() != nil:
		glog.Infof("Artifact URI as constant: %+v", importerSpec.GetArtifactUri().GetConstant())
		artifactUri = importerSpec.GetArtifactUri().GetConstant().GetStringValue()
		if artifactUri == "" {
			return nil, fmt.Errorf("empty Artifact URI constant value")
		}
	case importerSpec.GetArtifactUri().GetRuntimeParameter() != "":
		paramName := importerSpec.GetArtifactUri().GetRuntimeParameter()
		taskInput, ok := l.opts.TaskSpec.GetInputs().GetParameters()[paramName]
		if !ok {
			return nil, fmt.Errorf("cannot find parameter %s in task input to fetch artifact uri", paramName)
		}
		componentInput := taskInput.GetComponentInputParameter()
		var ioParam *apiV2.PipelineTask_InputOutputs_IOParameter
		for _, inputParam := range l.opts.ParentTask.GetInputs().GetParameters() {
			if inputParam.ParameterKey == componentInput {
				// Loop parents can carry multiple values for the same logical input
				// key, one per producing iteration, so importer runtime parameters
				// must select the value from the current iteration.
				if l.opts.IterationIndex != nil {
					if inputParam.GetProducer() == nil || inputParam.GetProducer().Iteration == nil ||
						*inputParam.GetProducer().Iteration != *l.opts.IterationIndex {
						continue
					}
				}
				ioParam = inputParam
				break
			}
		}
		if ioParam == nil {
			return nil, fmt.Errorf("cannot find parameter %s in parent task input to fetch artifact uri", componentInput)
		}
		artifactUri = ioParam.GetValue().GetStringValue()
		if artifactUri == "" {
			return nil, fmt.Errorf("empty artifact URI runtime value for parameter %s", paramName)
		}
	default:
		return nil, fmt.Errorf("artifact uri not provided")
	}

	// TODO(HumairAK): Allow user to specify a canonical artifact Name & Description when importing
	// For now we infer the name from the URI object name.
	artifactName, err := inferArtifactName(artifactUri)
	if err != nil {
		return nil, fmt.Errorf("failed to extract filename from artifact uri: %w", err)
	}
	artifact = &apiV2.Artifact{
		Name:        artifactName,
		Description: "",
		Type:        artifactType,
		Uri:         &artifactUri,
		CreatedAt:   timestamppb.Now(),
		Namespace:   l.opts.Namespace,
	}
	if importerSpec.Metadata != nil {
		artifact.Metadata = importerSpec.Metadata.GetFields()
	}
	artifact.Metadata = preserveArtifactSchema(artifact.Metadata, schemaTitleForMetadata, importerSpec.GetTypeSchema().GetSchemaVersion())
	if strings.HasPrefix(artifactUri, "oci://") {
		// OCI artifacts are not supported when workspace is used
		if l.opts.ImporterSpec.GetDownloadToWorkspace() {
			return nil, fmt.Errorf("importer workspace download does not support OCI registries")
		}

		if artifactType != apiV2.Artifact_Model {
			return nil, fmt.Errorf("the %s artifact type does not support OCI registries", apiV2.Artifact_Model)
		}
		return artifact, nil
	}

	// Download the artifact into the workspace
	if l.opts.ImporterSpec.GetDownloadToWorkspace() {
		localPath, err := LocalWorkspacePathForURI(artifactUri)
		if err != nil {
			return nil, fmt.Errorf("failed to get local path for uri %q: %w", artifactUri, err)
		}
		// Get the artifact output key from the component spec
		artifactKey, err := l.getArtifactOutputKey()
		if err != nil {
			return nil, fmt.Errorf("failed to get artifact output key: %w", err)
		}
		ctx := context.Background()
		glog.Infof("Downloading artifact %q (artifact key %q) to workspace path %q", artifactUri, artifactKey, localPath)
		err = l.objectStore.DownloadArtifact(ctx, artifactUri, localPath, artifactKey)
		if err != nil {
			return nil, fmt.Errorf("failed to download artifact to workspace: %w", err)
		}
	}
	return artifact, nil
}

func (l *ImportLauncher) getArtifactOutputKey() (string, error) {
	outputNames := make([]string, 0, len(l.opts.ComponentSpec.GetOutputDefinitions().GetArtifacts()))
	for name := range l.opts.ComponentSpec.GetOutputDefinitions().GetArtifacts() {
		outputNames = append(outputNames, name)
	}
	if len(outputNames) != 1 {
		return "", fmt.Errorf("failed to extract output artifact name from componentOutputSpec")
	}
	return outputNames[0], nil
}

const artifactSchemaTitleMetadataKey = "_kfp_schema_title"
const artifactSchemaVersionMetadataKey = "_kfp_schema_version"

func inferArtifactType(typeSchema *pipelinespec.ArtifactTypeSchema) (apiV2.Artifact_ArtifactType, string, error) {
	schemaType, err := getArtifactSchemaType(typeSchema)
	if err != nil {
		return apiV2.Artifact_TYPE_UNSPECIFIED, "", fmt.Errorf("failed to get schemaType from importer spec: %w", err)
	}
	artifactType, err := artifactTypeSchemaToArtifactType(schemaType)
	if err != nil {
		return apiV2.Artifact_Artifact, schemaType, nil
	}
	return artifactType, "", nil
}

func preserveArtifactSchema(metadata map[string]*structpb.Value, schemaTitle, schemaVersion string) map[string]*structpb.Value {
	if schemaTitle == "" && schemaVersion == "" {
		return metadata
	}
	metadata = maps.Clone(metadata)
	if metadata == nil {
		metadata = map[string]*structpb.Value{}
	}
	if schemaTitle != "" {
		metadata[artifactSchemaTitleMetadataKey] = structpb.NewStringValue(schemaTitle)
	}
	if schemaVersion != "" {
		metadata[artifactSchemaVersionMetadataKey] = structpb.NewStringValue(schemaVersion)
	}
	return metadata
}

// RuntimeArtifactSchemaAndMetadata restores the executor schema and removes
// internal schema markers before exposing metadata downstream.
func RuntimeArtifactSchemaAndMetadata(
	artifactType apiV2.Artifact_ArtifactType,
	metadata map[string]*structpb.Value,
) (*pipelinespec.ArtifactTypeSchema, map[string]*structpb.Value) {
	schemaTitle := artifactType.String()
	// Native enum names are not executor schema titles (Metric is system.Metrics).
	for title, nativeType := range artifactTypeSchemaToArtifactTypeMap {
		if nativeType == artifactType {
			schemaTitle = title
			break
		}
	}
	if storedTitle := metadata[artifactSchemaTitleMetadataKey].GetStringValue(); storedTitle != "" {
		schemaTitle = storedTitle
	}
	schema := &pipelinespec.ArtifactTypeSchema{
		Kind:          &pipelinespec.ArtifactTypeSchema_SchemaTitle{SchemaTitle: schemaTitle},
		SchemaVersion: metadata[artifactSchemaVersionMetadataKey].GetStringValue(),
	}
	restoredMetadata := maps.Clone(metadata)
	delete(restoredMetadata, artifactSchemaTitleMetadataKey)
	delete(restoredMetadata, artifactSchemaVersionMetadataKey)
	if len(restoredMetadata) == 0 {
		restoredMetadata = nil
	}
	return schema, restoredMetadata
}

func inferArtifactName(uri string) (string, error) {
	parsed, err := url.Parse(uri)
	if err != nil {
		return "", fmt.Errorf("invalid URI: %w", err)
	}
	// For cases like "s3://bucket/path/to/file.txt"
	if parsed.Scheme != "" && parsed.Host != "" {
		return path.Base(parsed.Path), nil
	}
	// For "https://minio.local/bucket/path/to/file.txt"
	if parsed.Scheme != "" && parsed.Host == "" {
		return path.Base(parsed.Path), nil
	}
	// For URLs without a scheme, e.g. "bucket/path/to/file.txt"
	cleaned := strings.TrimSuffix(uri, "/")
	return path.Base(cleaned), nil
}

// ObjectStoreDependencies interface implementation for ImportLauncher

func (l *ImportLauncher) GetOpenedBucketCache() map[string]*blob.Bucket {
	return l.openedBucketCache
}

func (l *ImportLauncher) SetOpenedBucket(key string, bucket *blob.Bucket) {
	l.openedBucketCache[key] = bucket
}

func (l *ImportLauncher) GetLauncherConfig() *config.Config {
	return l.launcherConfig
}

func (l *ImportLauncher) GetK8sClient() kubernetes.Interface {
	return l.clientManager.K8sClient()
}

func (l *ImportLauncher) GetNamespace() string {
	return l.opts.Namespace
}
