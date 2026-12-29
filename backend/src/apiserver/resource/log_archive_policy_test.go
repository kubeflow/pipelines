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

package resource

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/kubeflow/pipelines/backend/src/apiserver/archive"
	"github.com/kubeflow/pipelines/backend/src/apiserver/client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
)

func TestArchiveKeyPolicy(t *testing.T) {
	identity := &RunLogArchiveContext{RunID: "run-a", Namespace: "tenant-a", WorkflowName: "workflow-a"}
	good := "private-artifacts/tenant-a/workflow-a/2026/11/12/pod-a/main.log"
	for _, tc := range []struct {
		name, key, format string
		allowed           bool
	}{
		{"standard", good, "", true},
		{"other namespace", strings.Replace(good, "tenant-a", "tenant-b", 1), "", false},
		{"other workflow", strings.Replace(good, "workflow-a", "workflow-b", 1), "", false},
		{"retry child pod", strings.Replace(good, "pod-a", "pod-b", 1), "", true},
		{"escaped segment", strings.Replace(good, "pod-a", "%70od-a", 1), "", false},
		{"traversal", strings.Replace(good, "pod-a", "../pod-a", 1), "", false},
		{"invalid date", strings.Replace(good, "/11/12/", "/02/30/", 1), "", false},
		{"custom root", "logs/tenant-a/workflow-a/pod-a/main.log", "logs/{{workflow.namespace}}/{{workflow.name}}/{{pod.name}}", true},
		{"partial date", "logs/tenant-a/workflow-a/2026/pod-a/main.log", "logs/{{workflow.namespace}}/{{workflow.name}}/{{workflow.creationTimestamp.Y}}/{{pod.name}}", true},
		{"invalid partial date", "logs/tenant-a/workflow-a/13/pod-a/main.log", "logs/{{workflow.namespace}}/{{workflow.name}}/{{workflow.creationTimestamp.m}}/{{pod.name}}", false},
		{"repeated pod", "logs/tenant-a/workflow-a/pod-b/pod-b/main.log", "logs/{{workflow.namespace}}/{{workflow.name}}/{{pod.name}}/{{pod.name}}", true},
		{"inconsistent repeated pod", "logs/tenant-a/workflow-a/pod-b/pod-c/main.log", "logs/{{workflow.namespace}}/{{workflow.name}}/{{pod.name}}/{{pod.name}}", false},
		{"missing namespace", "logs/workflow-a/pod-a/main.log", "logs/{{workflow.name}}/{{pod.name}}", false},
		{"missing workflow", "logs/tenant-a/pod-a/main.log", "logs/{{workflow.namespace}}/{{pod.name}}", false},
		{"literal pod", "logs/tenant-a/workflow-a/pod-a/main.log", "logs/{{workflow.namespace}}/{{workflow.name}}/pod-a", false},
		{"partial placeholder", "logs/prefix-tenant-a/workflow-a/pod-a/main.log", "logs/prefix-{{workflow.namespace}}/{{workflow.name}}/{{pod.name}}", false},
		{"unknown placeholder", good, strings.Replace(defaultLogArchiveKeyFormat, "{{workflow.name}}", "{{workflow.uid}}", 1), false},
		{"query", good + "?x", "", false},
		{"control", strings.Replace(good, "pod-a", "pod-\ta", 1), "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KFP_LOG_ARCHIVE_KEY_FORMAT", tc.format)
			err := authorizeArchiveKey(tc.key, "pod-a", identity)
			if tc.allowed {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestArchiveNativeContextValidation(t *testing.T) {
	manager := &ResourceManager{}
	for _, tc := range []struct {
		name, namespace, workflow string
		imported, allowed         bool
	}{
		{"native", "tenant-a", "workflow-a", false, true},
		{"imported", "tenant-a", "workflow-a", true, true},
		{"invalid namespace", "tenant/a", "workflow-a", false, false},
		{"missing workflow", "tenant-a", "", false, false},
		{"invalid workflow", "tenant-a", "../workflow", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := &model.Run{UUID: "run-a", Namespace: tc.namespace, K8SName: tc.workflow}
			if tc.imported {
				run.ImportedFrom = "source"
			}
			identity, err := manager.runLogArchiveContext(t.Context(), run)
			if tc.allowed {
				require.NoError(t, err)
				require.Equal(t, &RunLogArchiveContext{RunID: "run-a", Namespace: "tenant-a", WorkflowName: "workflow-a", ArchiveOnly: tc.imported}, identity)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestMultiUserArchiveUsesNativeIdentity(t *testing.T) {
	previous := viper.Get(common.MultiUserMode)
	viper.Set(common.MultiUserMode, true)
	t.Cleanup(func() { viper.Set(common.MultiUserMode, previous) })
	t.Setenv("KFP_LOG_ARCHIVE_KEY_FORMAT", "")
	identity := &RunLogArchiveContext{RunID: "run-a", Namespace: "tenant-a", WorkflowName: "workflow-a"}
	good := "private-artifacts/tenant-a/workflow-a/2026/11/12/pod-a/main.log"
	for _, key := range []string{good, strings.Replace(good, "tenant-a", "tenant-b", 1), strings.Replace(good, "workflow-a", "workflow-b", 1), strings.Replace(good, "pod-a", "pod-b", 1)} {
		t.Run(key, func(t *testing.T) {
			// A forged namespace/name and bucket are not authorization inputs. API
			// storage reads use its configured bucket, not this repository claim.
			manifest := fmt.Sprintf(`{"apiVersion":"argoproj.io/v1alpha1","kind":"Workflow","metadata":{"name":"forged","namespace":"forged"},"status":{"nodes":{"pod-a":{"outputs":{"artifacts":[{"name":"main-logs","s3":{"bucket":"forged-bucket","key":%q}}]}}}}}`, key)
			objects := &readerOnlyObjectStore{files: map[string][]byte{key: []byte("synthetic log")}}
			manager := &ResourceManager{objectStore: objects, logArchive: archive.NewLogArchive("/logs", "main.log")}
			var dst bytes.Buffer
			err := manager.readRunLogFromArchive(context.Background(), manifest, "pod-a", &dst, identity)
			if key == good || key == strings.Replace(good, "pod-a", "pod-b", 1) {
				require.NoError(t, err)
				require.Equal(t, "synthetic log\n", dst.String())
				require.Equal(t, []string{key}, objects.getFileReaderPaths)
			} else {
				require.Error(t, err)
				require.Empty(t, dst.String())
				require.Empty(t, objects.getFileReaderPaths)
			}
		})
	}
}

func TestArchiveFallbackUsesAuthorizedLayout(t *testing.T) {
	identity := &RunLogArchiveContext{RunID: "run-a", Namespace: "tenant-a", WorkflowName: "workflow-a"}
	for _, tc := range []struct {
		name, format, key string
		withDate          bool
	}{
		{"default", "", "private-artifacts/tenant-a/workflow-a/2026/01/02/pod-a/main.log", true},
		{"custom", "logs/{{workflow.namespace}}/{{workflow.name}}/{{pod.name}}", "logs/tenant-a/workflow-a/pod-a/main.log", false},
		{"missing namespace", "logs/{{workflow.name}}/{{pod.name}}", "", false},
		{"missing date", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KFP_LOG_ARCHIVE_KEY_FORMAT", tc.format)
			manifest := `{"metadata":{"namespace":"foreign","name":"wrong"}}`
			if tc.withDate {
				manifest = `{"metadata":{"namespace":"foreign","name":"wrong","creationTimestamp":"2026-01-02T00:01:00Z"}}`
			}
			objects := &readerOnlyObjectStore{files: map[string][]byte{tc.key: []byte("archived")}}
			manager := &ResourceManager{objectStore: objects, logArchive: archive.NewLogArchive("/logs", "main.log")}
			var dst bytes.Buffer
			err := manager.readRunLogFromArchive(context.Background(), manifest, "pod-a", &dst, identity)
			if tc.key == "" {
				require.Error(t, err)
				require.NotErrorIs(t, err, ErrLogSourceUnavailable)
				require.Empty(t, objects.getFileReaderPaths)
				return
			}
			require.NoError(t, err)
			require.Equal(t, []string{tc.key}, objects.getFileReaderPaths)
			require.Equal(t, "archived\n", dst.String())
		})
	}
}

func TestArchiveHintsUseSameUTCDateAsArchiveKey(t *testing.T) {
	t.Setenv("KFP_LOG_ARCHIVE_KEY_FORMAT", "")
	const manifest = `{"metadata":{"creationTimestamp":"2026-11-13T00:15:00+02:00"}}`
	identity := &RunLogArchiveContext{Namespace: "tenant-a", WorkflowName: "workflow-a"}
	addArchiveHints(identity, manifest, "pod-a")
	require.Empty(t, identity.ArchiveKey)
	require.Equal(t, "2026-11-12T22:15:00Z", identity.WorkflowCreationTimestamp)

	execution, err := util.NewExecutionSpecJSON(util.CurrentExecutionType(), []byte(manifest))
	require.NoError(t, err)
	key, err := scopedArchiveKey(execution, "pod-a", identity)
	require.NoError(t, err)
	require.Equal(t, "private-artifacts/tenant-a/workflow-a/2026/11/12/pod-a/main.log", key)
}

func TestArchiveHintsDoNotReplaceNativeIdentity(t *testing.T) {
	identity := &RunLogArchiveContext{RunID: "run-a", Namespace: "tenant-a", WorkflowName: "workflow-a"}
	manifest := `{
  "metadata": {
    "namespace": "forged",
    "name": "forged",
    "creationTimestamp": "2026-11-12T12:00:00Z"
  },
  "status": {
    "artifactRepositoryRef": {
      "artifactRepository": {
        "s3": {
          "bucket": "foreign-bucket",
          "endpoint": "foreign.example",
          "insecure": true,
          "secretKeySecret": {
            "key": "not-returned"
          }
        }
      }
    },
    "nodes": {
      "pod-a": {
        "outputs": {
          "artifacts": [
            {
              "name": "main-logs",
              "s3": {
                "key": "foreign-key"
              }
            }
          ]
        }
      }
    }
  }
}`
	require.True(t, json.Valid([]byte(manifest)))
	addArchiveHints(identity, manifest, "pod-a")
	require.Equal(t, "tenant-a", identity.Namespace)
	require.Equal(t, "workflow-a", identity.WorkflowName)
	require.Equal(t, "foreign-bucket", identity.ArchiveBucket)
	require.Equal(t, "foreign.example", identity.ArchiveEndpoint)
	require.Equal(t, "foreign-key", identity.ArchiveKey)
	require.Equal(t, "2026-11-12T12:00:00Z", identity.WorkflowCreationTimestamp)
	require.NotNil(t, identity.ArchiveInsecure)
	require.True(t, *identity.ArchiveInsecure)
	addArchiveHints(identity, "invalid", "pod-a")
	require.Equal(t, "workflow-a", identity.WorkflowName)
}

func TestArchiveHintsResolveRetryChild(t *testing.T) {
	identity := &RunLogArchiveContext{RunID: "run-a", Namespace: "tenant-a", WorkflowName: "workflow-a"}
	key := "private-artifacts/tenant-a/workflow-a/2026/11/12/child-pod/main.log"
	manifest := fmt.Sprintf(`{"status":{"nodes":{"retry-parent":{"id":"retry-parent","type":"Retry","children":["child"]},"child":{"id":"child","outputs":{"artifacts":[{"name":"main-logs","s3":{"key":%q}}]}}}}}`, key)
	addArchiveHints(identity, manifest, "retry-parent")
	require.Equal(t, key, identity.ArchiveKey)
	t.Setenv("KFP_LOG_ARCHIVE_KEY_FORMAT", "")
	require.NoError(t, authorizeArchiveKey(identity.ArchiveKey, "retry-parent", identity))
}

func TestArchiveContextResolvesLegacyNamespace(t *testing.T) {
	for _, mode := range []string{"run reference", "experiment column", "experiment reference", "unresolved"} {
		t.Run(mode, func(t *testing.T) {
			clients, manager, run := initWithOneTimeRun(t)
			defer clients.Close()
			previous := viper.Get(common.MultiUserMode)
			viper.Set(common.MultiUserMode, true)
			t.Cleanup(func() { viper.Set(common.MultiUserMode, previous) })
			_, err := clients.DB().Exec(`UPDATE run_details SET Namespace = '', Name = 'workflow-a' WHERE UUID = ?`, run.UUID)
			require.NoError(t, err)
			_, err = clients.DB().Exec(`UPDATE experiments SET Namespace = '' WHERE UUID = ?`, run.ExperimentId)
			require.NoError(t, err)
			_, err = clients.DB().Exec(`DELETE FROM resource_references WHERE (ResourceUUID = ? OR ResourceUUID = ?) AND ReferenceType = ?`, run.UUID, run.ExperimentId, model.NamespaceResourceType)
			require.NoError(t, err)
			switch mode {
			case "experiment column":
				_, err = clients.DB().Exec(`UPDATE experiments SET Namespace = 'team-a' WHERE UUID = ?`, run.ExperimentId)
				require.NoError(t, err)
			case "run reference", "experiment reference":
				ref := model.ResourceReference{ResourceUUID: run.UUID, ResourceType: model.RunResourceType, ReferenceType: model.NamespaceResourceType, ReferenceUUID: "team-a", Relationship: model.OwnerRelationship}
				if mode == "experiment reference" {
					ref.ResourceUUID, ref.ResourceType = run.ExperimentId, model.ExperimentResourceType
				}
				payload, err := json.Marshal(ref)
				require.NoError(t, err)
				_, err = clients.DB().Exec(`INSERT INTO resource_references (ResourceUUID,ResourceType,ReferenceUUID,ReferenceName,ReferenceType,Relationship,Payload) VALUES (?,?,?,?,?,?,?)`, ref.ResourceUUID, ref.ResourceType, ref.ReferenceUUID, "", ref.ReferenceType, ref.Relationship, string(payload))
				require.NoError(t, err)
			}
			identity, err := manager.GetRunLogArchiveContext(t.Context(), run.UUID, "pod-a")
			if mode == "unresolved" {
				require.Error(t, err)
				require.Nil(t, identity)
			} else {
				require.NoError(t, err)
				require.Equal(t, "team-a", identity.Namespace)
				require.Equal(t, "workflow-a", identity.WorkflowName)
				require.Equal(t, run.UUID, identity.RunID)
			}
		})
	}
}

type missingLogPods struct{ client.KubernetesCoreInterface }

func (missingLogPods) PodClient(namespace string) coreclient.PodInterface {
	return fake.NewClientset().CoreV1().Pods(namespace)
}

// A namespace editor can rewrite the status of their own Workflow, and the
// persistence agent reports what it finds. The reported main-logs key nominates
// an object; it cannot widen a native run beyond its own namespace/workflow.
func TestNativeArchiveLogsStayInReportedRunScope(t *testing.T) {
	for _, scenario := range []string{"own workflow", "other workflow in namespace", "other namespace"} {
		t.Run(scenario, func(t *testing.T) {
			clients, manager, run := initWithOneTimeRun(t)
			defer clients.Close()
			previous := viper.Get(common.MultiUserMode)
			viper.Set(common.MultiUserMode, true)
			t.Cleanup(func() { viper.Set(common.MultiUserMode, previous) })
			t.Setenv("KFP_LOG_ARCHIVE_KEY_FORMAT", "")
			ctx := context.Background()

			namespace, workflowName := run.Namespace, run.K8SName
			switch scenario {
			case "other workflow in namespace":
				workflowName = "another-workflow"
			case "other namespace":
				namespace = "another-namespace"
			}
			key := fmt.Sprintf("private-artifacts/%s/%s/2026/11/12/pod-a/main.log", namespace, workflowName)

			// The tenant's edit, as `kubectl edit workflow` sends it.
			workflows := clients.ExecClient().Execution(run.Namespace)
			live, err := workflows.Get(ctx, run.K8SName, metav1.GetOptions{})
			require.NoError(t, err)
			workflow := live.(*util.Workflow)
			workflow.Status.Nodes = v1alpha1.Nodes{"pod-a": {ID: "pod-a", Outputs: &v1alpha1.Outputs{Artifacts: v1alpha1.Artifacts{{
				Name:             "main-logs",
				ArtifactLocation: v1alpha1.ArtifactLocation{S3: &v1alpha1.S3Artifact{Key: key}},
			}}}}}
			_, err = workflows.Update(ctx, workflow, metav1.UpdateOptions{})
			require.NoError(t, err)

			// The persistence agent stores the edited status with the run.
			reported, err := workflows.Get(ctx, run.K8SName, metav1.GetOptions{})
			require.NoError(t, err)
			_, err = manager.ReportWorkflowResource(ctx, reported)
			require.NoError(t, err)
			stored, err := manager.GetRun(run.UUID)
			require.NoError(t, err)
			require.Contains(t, string(stored.WorkflowRuntimeManifest), key)

			// A real Kubernetes NotFound response allows archive fallback.
			manager.k8sCoreClient = missingLogPods{}
			objects := &readerOnlyObjectStore{files: map[string][]byte{key: []byte("ARCHIVED_LOG\n")}}
			manager.objectStore = objects
			manager.logArchive = archive.NewLogArchive("/logs", "main.log")
			var dst bytes.Buffer
			err = manager.ReadLog(ctx, run.UUID, "pod-a", false, &dst)
			if scenario == "own workflow" {
				require.NoError(t, err)
				require.Equal(t, "ARCHIVED_LOG\n", dst.String())
				require.Equal(t, []string{key}, objects.getFileReaderPaths)
			} else {
				require.Error(t, err)
				require.Empty(t, dst.String())
				require.Empty(t, objects.getFileReaderPaths)
			}
		})
	}
}

// Imported runs retain their original storage scope but have no local execution.
func TestImportedArchiveOnlyLogs(t *testing.T) {
	for _, multiUser := range []bool{false, true} {
		for _, scenario := range []string{"standard", "foreign namespace", "foreign workflow", "missing workflow", "empty namespace", "unconfigured"} {
			t.Run(fmt.Sprintf("multiUser=%v/%s", multiUser, scenario), func(t *testing.T) {
				clients, manager, run := initWithOneTimeRun(t)
				defer clients.Close()
				previous := viper.Get(common.MultiUserMode)
				viper.Set(common.MultiUserMode, multiUser)
				t.Cleanup(func() { viper.Set(common.MultiUserMode, previous) })
				t.Setenv("KFP_LOG_ARCHIVE_KEY_FORMAT", "")
				key := "private-artifacts/tenant-a/workflow-a/2026/11/12/pod-a/main.log"
				name := "workflow-a"
				switch scenario {
				case "foreign namespace":
					key = strings.Replace(key, "tenant-a", "tenant-b", 1)
				case "foreign workflow":
					key = strings.Replace(key, "workflow-a", "workflow-b", 1)
				case "missing workflow":
					name = ""
				}
				manifest := fmt.Sprintf(`{"metadata":{"name":"untrusted-name","namespace":"untrusted-namespace"},"status":{"nodes":{"pod-a":{"outputs":{"artifacts":[{"name":"main-logs","s3":{"key":%q}}]}}}}}`, key)
				require.True(t, json.Valid([]byte(manifest)))
				_, err := clients.DB().Exec(`UPDATE run_details SET ImportedFrom = ?, Namespace = ?, Name = ?, WorkflowRuntimeManifest = ? WHERE UUID = ?`, "source-installation", "tenant-a", name, manifest, run.UUID)
				require.NoError(t, err)
				if scenario == "empty namespace" {
					priorNamespace := viper.Get(common.PodNamespace)
					viper.Set(common.PodNamespace, "tenant-a")
					t.Cleanup(func() { viper.Set(common.PodNamespace, priorNamespace) })
					_, err = clients.DB().Exec(`UPDATE run_details SET Namespace = '' WHERE UUID = ?`, run.UUID)
					require.NoError(t, err)
					_, err = clients.DB().Exec(`UPDATE experiments SET Namespace = '' WHERE UUID = ?`, run.ExperimentId)
					require.NoError(t, err)
					_, err = clients.DB().Exec(`DELETE FROM resource_references WHERE (ResourceUUID = ? OR ResourceUUID = ?) AND ReferenceType = ?`, run.UUID, run.ExperimentId, model.NamespaceResourceType)
					require.NoError(t, err)
				}
				// A local Pod collision cannot be consulted, even with follow=true.
				manager.k8sCoreClient = nil
				manager.execClient = nil
				manager.logArchive = archive.NewLogArchive("/logs", "main.log")
				if scenario == "unconfigured" {
					manager.logArchive = nil
				}
				objects := &readerOnlyObjectStore{files: map[string][]byte{key: []byte("IMPORTED_SHARED_STORAGE_LOG\n")}}
				manager.objectStore = objects
				var dst bytes.Buffer
				err = manager.ReadLog(context.Background(), run.UUID, "pod-a", true, &dst)
				if scenario == "standard" || (scenario == "empty namespace" && !multiUser) {
					require.NoError(t, err)
					require.Equal(t, "IMPORTED_SHARED_STORAGE_LOG\n", dst.String())
					require.Equal(t, []string{key}, objects.getFileReaderPaths)
					scope, err := manager.GetRunLogArchiveContext(t.Context(), run.UUID, "pod-a")
					require.NoError(t, err)
					require.True(t, scope.ArchiveOnly)
					require.Equal(t, "workflow-a", scope.WorkflowName)
				} else {
					require.Error(t, err)
					require.Empty(t, dst.String())
					require.Empty(t, objects.getFileReaderPaths)
				}
			})
		}
	}
}

func TestStandaloneNativeLogContextRetainsLegacyReader(t *testing.T) {
	clients, manager, run := initWithOneTimeRun(t)
	defer clients.Close()
	previous := viper.Get(common.MultiUserMode)
	viper.Set(common.MultiUserMode, false)
	t.Cleanup(func() { viper.Set(common.MultiUserMode, previous) })
	_, err := clients.DB().Exec(`UPDATE run_details SET Namespace = '', Name = '' WHERE UUID = ?`, run.UUID)
	require.NoError(t, err)
	manager.k8sCoreClient = nil
	scope, err := manager.GetRunLogArchiveContext(t.Context(), run.UUID, "pod-a")
	require.NoError(t, err)
	require.False(t, scope.ArchiveOnly)
	require.Equal(t, run.UUID, scope.RunID)
	require.Empty(t, scope.WorkflowName)
}

func TestLogPoolBudget(t *testing.T) {
	for _, tc := range []struct{ pool, limit int }{{1, 1}, {2, 1}, {7, 3}, {16, 8}, {100, 8}} {
		r := &ResourceManager{}
		r.SetLogPoolBudget(tc.pool)
		for range tc.limit {
			require.True(t, r.acquireLogLookup())
		}
		require.False(t, r.acquireLogLookup())
		for range tc.limit {
			r.releaseLogLookup()
		}
		require.True(t, r.acquireLogLookup())
		r.releaseLogLookup()
	}
}

func TestArtifactReadIndependentOfLogCapacity(t *testing.T) {
	clients, manager, run := initWithOneTimeRun(t)
	defer clients.Close()
	setMultiUserMode(t, true)
	ctx := multiUserContext()

	// Hold the only log lookup permit. An artifact read should still reach
	// its own access review.
	manager.SetLogPoolBudget(2)
	require.True(t, manager.acquireLogLookup())
	defer manager.releaseLogLookup()
	_, err := manager.AuthorizeRunLog(ctx, run.UUID, func(string) bool { return true })
	require.ErrorIs(t, err, ErrLogCapacity)
	require.NoError(t, manager.AuthorizeRunArtifact(ctx, run.UUID))
}
