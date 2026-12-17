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

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/kfpruntime"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/kubeflow/pipelines/backend/src/v2/objectstore"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// useKFPRuntime selects the KFP runtime with an executor for one test, or
// Argo Workflows when no executor is named.
func useKFPRuntime(t *testing.T, executor string) {
	t.Helper()
	previousEngine, previousExecutor := viper.Get(common.RuntimeEngine), viper.Get(common.RuntimeExecutor)
	t.Cleanup(func() {
		viper.Set(common.RuntimeEngine, previousEngine)
		viper.Set(common.RuntimeExecutor, previousExecutor)
	})
	engine := common.RuntimeEngineKFP
	if executor == "" {
		engine = common.RuntimeEngineArgo
	}
	viper.Set(common.RuntimeEngine, engine)
	viper.Set(common.RuntimeExecutor, executor)
}

// TestKFPRuntimeClassifiesEveryAPIMethod makes adding an API method a
// conscious decision: it must be listed as working without Kubernetes or as
// rejected, never left to the default.
func TestKFPRuntimeClassifiesEveryAPIMethod(t *testing.T) {
	clients := resource.NewFakeClientManagerOrFatalV2()
	t.Cleanup(func() { require.NoError(t, clients.Close()) })
	rpc := grpc.NewServer()
	registerRPCServices(rpc, resource.NewResourceManager(clients, &resource.ResourceManagerOptions{}))
	registered := map[string]bool{}
	for service, info := range rpc.GetServiceInfo() {
		for _, method := range info.Methods {
			registered[serviceMethod("/"+service+"/"+method.Name)] = true
		}
	}
	require.NotEmpty(t, registered)

	for method := range registered {
		_, rejected := kfpRuntimeUnsupportedMethods[method]
		assert.True(t, kfpRuntimeMethods[method] != rejected,
			"%s must be in exactly one of kfpRuntimeMethods and kfpRuntimeUnsupportedMethods", method)
	}
	for method := range kfpRuntimeMethods {
		assert.True(t, registered[method], "%s is classified but not registered", method)
	}
	for method := range kfpRuntimeUnsupportedMethods {
		assert.True(t, registered[method], "%s is classified but not registered", method)
	}
}

// The server knows the executors of the runtime when it starts, whether or
// not it is the one that executes the runs.
func TestValidateRuntime_KnowsTheExecutorsOfTheRuntime(t *testing.T) {
	for _, executor := range []string{"docker", "subprocess"} {
		useKFPRuntime(t, executor)
		require.NoError(t, validateRuntime(), executor)
	}
	useKFPRuntime(t, "podman")
	require.ErrorContains(t, validateRuntime(), `Runtime.Executor="podman" is not a supported executor; use one of: docker, subprocess`)
	useKFPRuntime(t, "")
	require.NoError(t, validateRuntime(), "Argo Workflows needs no executor")
}

func TestKFPRuntimeInterceptor(t *testing.T) {
	useKFPRuntime(t, "docker")
	called := false
	handler := func(context.Context, interface{}) (interface{}, error) {
		called = true
		return "ok", nil
	}

	response, err := kfpRuntimeInterceptor(context.Background(), nil,
		&grpc.UnaryServerInfo{FullMethod: "/kubeflow.pipelines.backend.api.v2.RunService/ListRuns"}, handler)
	require.NoError(t, err)
	assert.Equal(t, "ok", response)
	assert.True(t, called)

	for method, wantReason := range map[string]string{
		"/kubeflow.pipelines.backend.api.v2.RecurringRunService/CreateRecurringRun":      recurringRunsUnsupported,
		"/kubeflow.pipelines.backend.api.v2beta1.RecurringRunService/CreateRecurringRun": recurringRunsUnsupported,
		"/kubeflow.pipelines.backend.api.v2.ReportService/ReportWorkflow":                argoOnly,
		"/kubeflow.pipelines.backend.api.v2.RunService/RetryRun":                         runRetryUnsupported,
		// A method added without classification is rejected, not passed on.
		"/kubeflow.pipelines.backend.api.v2.RunService/SomeFutureMethod": notPortedYet,
	} {
		called = false
		_, err := kfpRuntimeInterceptor(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: method}, handler)
		assert.False(t, called, method)
		assert.Equal(t, codes.Unimplemented, status.Code(err), method)
		assert.Contains(t, err.Error(), wantReason, method)
		assert.Contains(t, err.Error(), "Runtime.Engine=kfp", method)
	}
}

func TestUnaryInterceptors_GateOnlyWithKFPRuntime(t *testing.T) {
	// invoke runs a request through the chain as the gRPC server would.
	invoke := func(method string) (bool, error) {
		reached := false
		handler := func(context.Context, interface{}) (interface{}, error) {
			reached = true
			return nil, nil
		}
		chain := unaryInterceptors()
		for index := len(chain) - 1; index >= 0; index-- {
			interceptor, next := chain[index], handler
			handler = func(ctx context.Context, req interface{}) (interface{}, error) {
				return interceptor(ctx, req, &grpc.UnaryServerInfo{FullMethod: method}, next)
			}
		}
		_, err := handler(context.Background(), nil)
		return reached, err
	}
	const retryRun = "/kubeflow.pipelines.backend.api.v2.RunService/RetryRun"

	useKFPRuntime(t, "")
	reached, err := invoke(retryRun)
	require.NoError(t, err)
	assert.True(t, reached, "Argo deployments are not gated")

	useKFPRuntime(t, "docker")
	reached, err = invoke(retryRun)
	assert.False(t, reached)
	// The caller must see the rejection itself, not an internal error.
	assert.Equal(t, codes.Unimplemented, status.Code(err))
}

func TestHealthzAdvertisesRecurringRunSupport(t *testing.T) {
	read := func() map[string]capability {
		recorder := httptest.NewRecorder()
		router := buildHTTPRouter(HTTPRouterDeps{}, http.NotFoundHandler(), "database")
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/apis/v2/healthz", nil))
		require.Equal(t, http.StatusOK, recorder.Code)
		var body struct {
			MultiUser     *bool                 `json:"multi_user"`
			PipelineStore string                `json:"pipeline_store"`
			Capabilities  map[string]capability `json:"capabilities"`
		}
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
		require.NotNil(t, body.MultiUser, "existing fields are preserved")
		require.Equal(t, "database", body.PipelineStore)
		return body.Capabilities
	}

	useKFPRuntime(t, "")
	assert.Equal(t, capability{Supported: true}, read()["recurring_runs"])
	assert.Equal(t, capability{Supported: true}, read()["run_retry"])

	useKFPRuntime(t, "docker")
	assert.Equal(t, capability{Supported: false, Reason: recurringRunsUnsupported}, read()["recurring_runs"])
	assert.False(t, read()["run_retry"].Supported)
	assert.NotEmpty(t, read()["run_retry"].Reason)
}

func TestKFPRuntimeUnsupportedRoute(t *testing.T) {
	useKFPRuntime(t, "docker")
	recorder := httptest.NewRecorder()
	kfpRuntimeUnsupportedRoute("Reading pod logs", notPortedYet)(recorder, httptest.NewRequest(http.MethodGet, "/", nil))
	assert.Equal(t, http.StatusNotImplemented, recorder.Code)
	assert.Contains(t, recorder.Body.String(), "Reading pod logs is not available")
}

func TestLoopbackEndpoint(t *testing.T) {
	for listen, want := range map[string]string{
		":8887":          "localhost:8887",
		"0.0.0.0:8887":   "localhost:8887",
		"[::]:8887":      "localhost:8887",
		"127.0.0.1:8887": "127.0.0.1:8887",
		"[::1]:8887":     "[::1]:8887",
		"localhost:8887": "localhost:8887",
	} {
		endpoint, err := loopbackEndpoint(listen)
		require.NoError(t, err, listen)
		assert.Equal(t, want, endpoint, listen)
	}
	_, err := loopbackEndpoint("8887")
	require.ErrorContains(t, err, "use [host]:port")
}

func TestExitAfterTermination_WaitsForTheSignalAndTheWorker(t *testing.T) {
	ctx, terminate := context.WithCancel(context.Background())
	workerStopped, exited := make(chan struct{}), make(chan struct{})
	go exitAfterTermination(ctx, workerStopped, func() { close(exited) })

	stillRunning := func(reason string) {
		t.Helper()
		select {
		case <-exited:
			t.Fatal(reason)
		case <-time.After(50 * time.Millisecond):
		}
	}
	stillRunning("the server must keep running until it is asked to stop")
	terminate()
	stillRunning("the server must not exit while the worker still holds runs")
	close(workerStopped)
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("the server did not exit after the worker stopped")
	}
}

type fakeCollector struct{ calls int }

func (c *fakeCollector) CollectGarbage(context.Context) kfpruntime.GarbageReport {
	c.calls++
	return kfpruntime.GarbageReport{Settled: []string{"run-1"}, Kept: map[string]string{"run-2": "its workload has not stopped yet"}, Attempts: 3}
}

func TestCollectGarbageHandler(t *testing.T) {
	collector := &fakeCollector{}
	handler := collectGarbageHandler(collector)

	// Reading must not change anything.
	response := httptest.NewRecorder()
	handler(response, httptest.NewRequest(http.MethodGet, "/apis/v2/runtime/garbage-collection", nil))
	assert.Equal(t, http.StatusMethodNotAllowed, response.Code)
	assert.Zero(t, collector.calls)

	response = httptest.NewRecorder()
	handler(response, httptest.NewRequest(http.MethodPost, "/apis/v2/runtime/garbage-collection", nil))
	require.Equal(t, http.StatusOK, response.Code)
	assert.Equal(t, 1, collector.calls)
	assert.JSONEq(t, `{"settled":["run-1"],"kept":{"run-2":"its workload has not stopped yet"},"attempts":3}`, response.Body.String())

	// A server whose runs are executed elsewhere has nothing to collect with.
	response = httptest.NewRecorder()
	collectGarbageHandler(nil)(response, httptest.NewRequest(http.MethodPost, "/apis/v2/runtime/garbage-collection", nil))
	assert.Equal(t, http.StatusNotImplemented, response.Code)
	assert.Contains(t, response.Body.String(), "independent worker")
}

func TestKFPRuntimeWorkerLayout(t *testing.T) {
	t.Cleanup(func() { viper.Set(runtimeWorker, nil) })

	layout, err := kfpRuntimeWorkerLayout()
	require.NoError(t, err)
	assert.Equal(t, embeddedWorker, layout, "an API server executes runs itself unless told otherwise")

	viper.Set(runtimeWorker, "external")
	layout, err = kfpRuntimeWorkerLayout()
	require.NoError(t, err)
	assert.Equal(t, externalWorker, layout)

	viper.Set(runtimeWorker, "sidecar")
	_, err = kfpRuntimeWorkerLayout()
	require.ErrorContains(t, err, `Runtime.Worker="sidecar" is not a worker layout`)
}

func TestRunIndependentWorker_RefusesAnUnsafeConfiguration(t *testing.T) {
	t.Cleanup(func() {
		viper.Set(runtimeWorker, nil)
		viper.Set(runtimeAPIServerAddress, nil)
	})
	ctx := context.Background()

	useKFPRuntime(t, "")
	require.ErrorContains(t, runIndependentWorker(ctx, nil, nil, nil), "needs the KFP runtime")

	// With the server's embedded worker still on, two workers would execute
	// the same runs.
	useKFPRuntime(t, "docker")
	require.ErrorContains(t, runIndependentWorker(ctx, nil, nil, nil), "needs Runtime.Worker=external")

	viper.Set(runtimeWorker, "external")
	require.ErrorContains(t, runIndependentWorker(ctx, nil, nil, nil), "set Runtime.APIServerAddress")
}

// A process that executes runs claims its installation before it opens the
// database: whoever deletes the installation's data holds the same lock, and
// must not find a server that already has the database open.
func TestClaimKFPRuntimeInstallation_IsTakenByWhoeverExecutesRuns(t *testing.T) {
	data := t.TempDir()
	database := filepath.Join(data, "metadata.sqlite")
	for name, value := range map[string]any{
		"DBDriverName":               "sqlite",
		"DBConfig.SQLiteConfig.Path": database,
		objectStoreLocalRoot:         filepath.Join(data, "artifacts"),
		runtimeStagingRoot:           nil,
		runtimeWorker:                nil,
	} {
		viper.Set(name, value)
		t.Cleanup(func() { viper.Set(name, nil) })
	}

	// Without the KFP runtime nothing is claimed.
	useKFPRuntime(t, "")
	held, err := claimKFPRuntimeInstallation(false)
	require.NoError(t, err)
	require.Nil(t, held)

	// A server with an embedded worker claims the installation, and the
	// database need not exist for that.
	useKFPRuntime(t, "subprocess")
	server, err := claimKFPRuntimeInstallation(false)
	require.NoError(t, err)
	require.NotNil(t, server)
	assert.NoFileExists(t, database, "the installation was claimed after its database was opened")
	lock, err := kfpruntime.ResolveWorkerLockPath(database, "")
	require.NoError(t, err)
	assert.FileExists(t, lock)

	// A second one over the same database is refused, before it opens it.
	_, err = claimKFPRuntimeInstallation(false)
	require.ErrorContains(t, err, "already executes the runs of this installation")
	server.Release()

	// With an independent worker the server claims nothing, and the worker
	// does. The server has the database open all the same, and says so
	// before it opens it.
	viper.Set(runtimeWorker, externalWorker)
	held, err = claimKFPRuntimeInstallation(false)
	require.NoError(t, err)
	require.Nil(t, held)
	use, err := useKFPRuntimeDatabase()
	require.NoError(t, err)
	require.NotNil(t, use)
	assert.NoFileExists(t, database)
	useLock, err := kfpruntime.ResolveDatabaseUsePath(database)
	require.NoError(t, err)
	assert.FileExists(t, useLock)
	use.Release()
	worker, err := claimKFPRuntimeInstallation(true)
	require.NoError(t, err)
	require.NotNil(t, worker)
	worker.Release()

	// The worker itself refuses to be built without the claim.
	_, err = newKFPRuntimeWorker(nil, nil, "127.0.0.1:8887", nil)
	require.ErrorContains(t, err, "needs the claim to its installation")

	// A database path whose links lead back to themselves names no
	// database. Nothing is locked by such a name, and nothing opened.
	loop := filepath.Join(data, "loop.sqlite")
	require.NoError(t, os.Symlink(loop, loop))
	viper.Set("DBConfig.SQLiteConfig.Path", loop)
	_, err = useKFPRuntimeDatabase()
	require.ErrorContains(t, err, "cannot be told from others by its path")
	_, err = claimKFPRuntimeInstallation(true)
	require.ErrorContains(t, err, "cannot be told from others by its paths")
	viper.Set("DBConfig.SQLiteConfig.Path", database)

	// With a database server and no directories configured there is no
	// lock to take. That is not the problem the operator is told about:
	// the missing settings are.
	viper.Set("DBDriverName", "mysql")
	viper.Set(objectStoreLocalRoot, nil)
	held, err = claimKFPRuntimeInstallation(true)
	require.NoError(t, err)
	require.Nil(t, held)
	_, err = newKFPRuntimeWorker(nil, nil, "127.0.0.1:8887", held)
	require.ErrorContains(t, err, "needs a staging directory, a workspace directory and a default pipeline root")
}

// Runs that name no pipeline root of their own use the server's. One that
// nothing can be written under, such as a directory outside the artifact
// root, is refused when the worker starts: every such run would execute its
// tasks and then have nowhere to publish what they produced.
func TestNewKFPRuntimeWorker_RefusesADefaultPipelineRootItCannotWriteTo(t *testing.T) {
	data := t.TempDir()
	artifacts, err := objectstore.SetLocalRoot(filepath.Join(data, "artifacts"))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := objectstore.SetLocalRoot("")
		require.NoError(t, err)
		viper.Set(objectStoreLocalRoot, nil)
		viper.Set(runtimeDefaultPipelineRoot, nil)
	})
	useKFPRuntime(t, "subprocess")
	viper.Set(objectStoreLocalRoot, artifacts)
	viper.Set(runtimeDefaultPipelineRoot, "file://"+filepath.ToSlash(filepath.Join(data, "elsewhere")))
	held, err := kfpruntime.HoldWorkerLock(filepath.Join(data, "worker.lock"), "")
	require.NoError(t, err)
	defer held.Release()

	_, err = newKFPRuntimeWorker(nil, nil, "127.0.0.1:8887", held)
	require.ErrorContains(t, err, "the default pipeline root (Runtime.DefaultPipelineRoot) cannot be used")
	require.ErrorContains(t, err, "is outside the local artifact root")
}

// The locks are named after where the database is, links followed. A link
// can be removed between working the name out and taking the lock, by
// whoever deletes the data just then. The lock that is kept is one for the
// name the database has when it is held.
func TestHoldByName_TakesTheLockOfTheNameTheDatabaseEndsUpWith(t *testing.T) {
	directory := t.TempDir()
	before := filepath.Join(directory, "before.use.lock")
	after := filepath.Join(directory, "after.use.lock")
	asked := 0
	// The name changes once, right after it was first worked out.
	name := func() (string, error) {
		asked++
		if asked == 1 {
			return before, nil
		}
		return after, nil
	}

	held, err := holdByName(name, kfpruntime.UseDatabase)
	require.NoError(t, err)
	t.Cleanup(held.Release)

	// The first lock was let go: nothing holds the old name.
	exclusive := func(path string) bool {
		_, err := kfpruntime.HoldWorkerLock(path, "")
		return err == nil
	}
	assert.True(t, exclusive(before), "a lock is held for a name the database no longer has")
	assert.False(t, exclusive(after), "the name the database has now is not locked")

	// A name that never settles is an error, with nothing left held.
	turn := 0
	_, err = holdByName(func() (string, error) {
		turn++
		return filepath.Join(directory, fmt.Sprintf("turn-%d.use.lock", turn)), nil
	}, kfpruntime.UseDatabase)
	require.ErrorContains(t, err, "kept changing while it was being locked")
	for index := 1; index <= turn; index++ {
		path := filepath.Join(directory, fmt.Sprintf("turn-%d.use.lock", index))
		if _, statErr := os.Stat(path); statErr == nil {
			assert.True(t, exclusive(path), path)
		}
	}

	// A path that stops having a name once the lock is held, because its
	// link was turned into one that leads back to itself, is an error, and
	// the lock that was taken under its earlier name is let go.
	changed := filepath.Join(directory, "changed.use.lock")
	looked := 0
	_, err = holdByName(func() (string, error) {
		looked++
		if looked == 1 {
			return changed, nil
		}
		return "", errors.New("its links do not end")
	}, kfpruntime.UseDatabase)
	require.ErrorContains(t, err, "its links do not end")
	assert.True(t, exclusive(changed), "a lock is held under a name the database may not have")
}

// The same with a real link: a database path that is turned into a link to
// itself while its lock is being taken. The name the lock was taken under is
// then no name of the database any more, and no other can be worked out, so
// the lock is let go and the start refused.
func TestHoldByName_RefusesALinkThatBecomesALoopWhileItsLockIsTaken(t *testing.T) {
	directory := t.TempDir()
	database := filepath.Join(directory, "real.sqlite")
	link := filepath.Join(directory, "metadata.sqlite")
	require.NoError(t, os.Symlink(database, link))
	underTheDatabase, err := kfpruntime.ResolveDatabaseUsePath(database)
	require.NoError(t, err)

	_, err = holdByName(
		func() (string, error) { return kfpruntime.ResolveDatabaseUsePath(link) },
		func(path string) (*kfpruntime.DatabaseUse, error) {
			require.Equal(t, underTheDatabase, path, "the lock is taken where the link leads")
			held, err := kfpruntime.UseDatabase(path)
			// Now the link is changed, with the lock held.
			require.NoError(t, os.Remove(link))
			require.NoError(t, os.Symlink(link, link))
			return held, err
		})

	require.ErrorContains(t, err, "symbolic links", "a lock was accepted for a path that has no name any more")
	// Nothing is left locked: whoever deletes the data can take the lock.
	_, err = kfpruntime.HoldWorkerLock(underTheDatabase, "")
	require.NoError(t, err, "the lock taken under the earlier name was not let go")
}
