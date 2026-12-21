// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package plugins

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"testing"
	"time"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

func creationPluginOutput(parentID string) *apiv2.PluginOutput {
	return &apiv2.PluginOutput{Entries: map[string]*apiv2.MetadataValue{
		EntryRootRunID: {Value: structpb.NewStringValue(parentID)},
	}}
}

func TestSetExecutionPluginParents(t *testing.T) {
	for _, populated := range []bool{false, true} {
		run := &PendingRun{}
		execution := newFakeExecutionSpec()
		execution.SetAnnotations(AnnotationKeyPluginParents, `{"spoofed":"parent"}`)
		expected := `{}`
		if populated {
			output := creationPluginOutput("parent-1")
			output.StateMessage = "not runtime ownership metadata"
			require.NoError(t, SetPendingRunPluginOutput(run, "test", output))
			expected = `{"test":"parent-1"}`
		}
		require.NoError(t, SetExecutionPluginParents(run, execution))
		require.JSONEq(t, expected, execution.ExecutionObjectMeta().Annotations[AnnotationKeyPluginParents])
	}
}

type discardedCreationHandler struct {
	fakeHandler
	ended []*PersistedRun
}

func (h *discardedCreationHandler) OnRunEnd(_ context.Context, run *PersistedRun, _ interface{}) (bool, error) {
	h.ended = append(h.ended, run)
	if h.endBool {
		run.PluginsOutput[h.name].State = apiv2.PluginState_PLUGIN_FAILED
	}
	return h.endBool, h.endErr
}

func TestOnRunCreationDiscardedPreservesWinningParentsAndOutput(t *testing.T) {
	for _, test := range []struct {
		name       string
		parents    string
		wantCalls  int
		wantError  bool
		cleanupErr bool
	}{
		{name: "distinct parent", parents: `{"test":"parent-1"}`, wantCalls: 1},
		{name: "shared parent", parents: `{"test":"parent-2"}`},
		{name: "creator had no parents", parents: `{}`, wantCalls: 1},
		{name: "legacy execution", wantError: true},
		{name: "malformed metadata", parents: `{`, wantError: true},
		{name: "null metadata", parents: `null`, wantError: true},
		{name: "cleanup failure", parents: `{}`, wantCalls: 1, wantError: true, cleanupErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			handler := &discardedCreationHandler{fakeHandler: fakeHandler{
				name: "test", pluginConfig: &PluginConfig{}, endBool: test.cleanupErr,
			}}
			store := &fakeRunPluginOutputStoreWithError{}
			dispatcher, err := NewRunPluginDispatcherImpl([]RunPluginHandler{handler}, &fakeKubeClientProvider{}, store)
			require.NoError(t, err)
			run := &PendingRun{RunID: "run-1", Namespace: "ns1"}
			require.NoError(t, SetPendingRunPluginOutput(run, "test", creationPluginOutput("parent-2")))
			execution := newFakeExecutionSpec()
			if test.parents != "" {
				execution.SetAnnotations(AnnotationKeyPluginParents, test.parents)
			}
			err = dispatcher.OnRunCreationDiscarded(context.Background(), run, execution)
			if test.wantError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Len(t, handler.ended, test.wantCalls)
			if test.wantCalls > 0 {
				require.Equal(t, string(model.RuntimeStateCanceled), handler.ended[0].State)
				require.Equal(t, "parent-2", GetParentRunID(handler.ended[0].PluginsOutput["test"]))
			}
			require.Zero(t, store.callCount, "cleanup must never persist the discarded request's output")
		})
	}
}

func TestOnRunCreationRejectedFinalizesParentsWithoutPersisting(t *testing.T) {
	for _, test := range []struct {
		name       string
		output     *apiv2.PluginOutput
		wantCalls  int
		wantError  bool
		cleanupErr bool
	}{
		{name: "created parent", output: creationPluginOutput("parent-1"), wantCalls: 1},
		{name: "no parent", output: &apiv2.PluginOutput{StateMessage: "config resolution failed"}},
		{name: "cleanup failure", output: creationPluginOutput("parent-1"), wantCalls: 1, wantError: true, cleanupErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			handler := &discardedCreationHandler{fakeHandler: fakeHandler{
				name: "test", pluginConfig: &PluginConfig{}, endBool: test.cleanupErr,
			}}
			store := &fakeRunPluginOutputStoreWithError{}
			dispatcher, err := NewRunPluginDispatcherImpl([]RunPluginHandler{handler}, &fakeKubeClientProvider{}, store)
			require.NoError(t, err)
			run := &PendingRun{RunID: "run-1", Namespace: "ns1"}
			require.NoError(t, SetPendingRunPluginOutput(run, "test", test.output))
			err = dispatcher.OnRunCreationRejected(context.Background(), run)
			if test.wantError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Len(t, handler.ended, test.wantCalls)
			if test.wantCalls > 0 {
				require.Equal(t, string(model.RuntimeStateFailed), handler.ended[0].State)
				require.Equal(t, "parent-1", GetParentRunID(handler.ended[0].PluginsOutput["test"]))
			}
			require.Zero(t, store.callCount, "cleanup must never persist the rejected request's output")
		})
	}
}

// CreateRun uses OnRunCreationRejected for every failure before a Workflow
// exists, so it must finalize each created parent even when an earlier
// handler's cleanup fails.
func TestOnRunCreationRejectedFinalizesEveryCreatedParent(t *testing.T) {
	newHandler := func(name string, endErr error) *discardedCreationHandler {
		return &discardedCreationHandler{fakeHandler: fakeHandler{name: name, pluginConfig: &PluginConfig{}, endErr: endErr}}
	}
	first := newHandler("first", errors.New("mlflow unavailable"))
	second := newHandler("second", nil)
	noParent := newHandler("no-parent", nil)
	notReached := newHandler("not-reached", nil)
	store := &fakeRunPluginOutputStoreWithError{}
	dispatcher, err := NewRunPluginDispatcherImpl([]RunPluginHandler{first, second, noParent, notReached}, &fakeKubeClientProvider{}, store)
	require.NoError(t, err)
	run := &PendingRun{RunID: "run-1", Namespace: "ns1"}
	require.NoError(t, SetPendingRunPluginOutput(run, "first", creationPluginOutput("parent-1")))
	require.NoError(t, SetPendingRunPluginOutput(run, "second", creationPluginOutput("parent-2")))
	require.NoError(t, SetPendingRunPluginOutput(run, "no-parent", &apiv2.PluginOutput{StateMessage: "config resolution failed"}))

	err = dispatcher.OnRunCreationRejected(context.Background(), run)

	require.ErrorContains(t, err, "mlflow unavailable")
	require.Len(t, first.ended, 1)
	require.Len(t, second.ended, 1, "a failed cleanup must not skip the next handler's parent")
	require.Equal(t, string(model.RuntimeStateFailed), second.ended[0].State)
	require.Equal(t, "parent-2", GetParentRunID(second.ended[0].PluginsOutput["second"]))
	require.Empty(t, noParent.ended, "a handler that created no parent has nothing to finalize")
	require.Empty(t, notReached.ended, "a handler without plugin output has nothing to finalize")
	require.Zero(t, store.callCount, "cleanup must never persist the rejected request's output")
}

type recoveringHandler struct {
	discardedCreationHandler
	open         map[string]*apiv2.PluginOutput
	recoverErr   error
	recoverDelay time.Duration
	recovered    []string
	endBudget    time.Duration
}

func (h *recoveringHandler) RecoverParent(_ context.Context, runID, namespace, parentID string, _ interface{}) (*apiv2.PluginOutput, error) {
	h.recovered = append(h.recovered, runID+"/"+namespace+"/"+parentID)
	time.Sleep(h.recoverDelay)
	return h.open[parentID], h.recoverErr
}

func (h *recoveringHandler) OnRunEnd(ctx context.Context, run *PersistedRun, cfg interface{}) (bool, error) {
	if deadline, ok := ctx.Deadline(); ok {
		h.endBudget = time.Until(deadline)
	}
	return h.discardedCreationHandler.OnRunEnd(ctx, run, cfg)
}

func newRecoveringDispatcher(t *testing.T, handler *recoveringHandler) *RunPluginDispatcherImpl {
	t.Helper()
	dispatcher, err := NewRunPluginDispatcherImpl([]RunPluginHandler{handler}, &fakeKubeClientProvider{}, &fakeRunPluginOutputStoreWithError{})
	require.NoError(t, err)
	return dispatcher
}

func newRecoveringHandler(open map[string]*apiv2.PluginOutput) *recoveringHandler {
	return &recoveringHandler{
		discardedCreationHandler: discardedCreationHandler{fakeHandler: fakeHandler{name: "test", pluginConfig: &PluginConfig{}}},
		open:                     open,
	}
}

func TestRecoverPluginsOutput(t *testing.T) {
	open := map[string]*apiv2.PluginOutput{"parent-1": creationPluginOutput("parent-1")}
	for _, test := range []struct {
		name        string
		parents     string
		recoverErr  error
		wantCalls   []string
		wantOutputs int
		wantError   bool
		wantRetry   bool
	}{
		{name: "no annotation"},
		{name: "no parents", parents: `{}`},
		{name: "malformed annotation", parents: `{`, wantError: true},
		{name: "open parent", parents: `{"test":"parent-1"}`, wantCalls: []string{"run-1/ns1/parent-1"}, wantOutputs: 1},
		{name: "parent that is not open", parents: `{"test":"parent-2"}`, wantCalls: []string{"run-1/ns1/parent-2"}},
		{name: "parent of an unknown plugin", parents: `{"other":"parent-1"}`},
		{name: "backend error", parents: `{"test":"parent-1"}`, recoverErr: errors.New("unavailable"), wantCalls: []string{"run-1/ns1/parent-1"}, wantError: true},
		{name: "backend timeout", parents: `{"test":"parent-1"}`, recoverErr: context.DeadlineExceeded, wantCalls: []string{"run-1/ns1/parent-1"}, wantError: true, wantRetry: true},
		{name: "backend connection reset", parents: `{"test":"parent-1"}`, recoverErr: fmt.Errorf("get run: %w", syscall.ECONNRESET), wantCalls: []string{"run-1/ns1/parent-1"}, wantError: true, wantRetry: true},
		{name: "handler marks the error transient", parents: `{"test":"parent-1"}`, recoverErr: TransientRecoveryError(errors.New("unavailable")), wantCalls: []string{"run-1/ns1/parent-1"}, wantError: true, wantRetry: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			handler := newRecoveringHandler(open)
			handler.recoverErr = test.recoverErr
			execution := newFakeExecutionSpec()
			if test.parents != "" {
				execution.SetAnnotations(AnnotationKeyPluginParents, test.parents)
			}

			outputs, err := newRecoveringDispatcher(t, handler).RecoverPluginsOutput(context.Background(), "run-1", "ns1", execution)

			if test.wantError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, test.wantCalls, handler.recovered)
			require.Len(t, outputs, test.wantOutputs)
			if test.wantOutputs > 0 {
				require.Equal(t, "parent-1", GetParentRunID(outputs["test"]))
			}
			require.Equal(t, test.wantRetry, errors.Is(err, ErrTransientRecovery))
		})
	}
}

func TestRecoverPluginsOutputRejectsNilExecution(t *testing.T) {
	_, err := newRecoveringDispatcher(t, newRecoveringHandler(nil)).RecoverPluginsOutput(context.Background(), "run-1", "ns1", nil)
	require.Error(t, err)
}

func TestOnOrphanRemovedFailsOnlyConfirmedParents(t *testing.T) {
	open := map[string]*apiv2.PluginOutput{"parent-1": creationPluginOutput("parent-1")}
	for _, test := range []struct {
		name       string
		parents    string
		recoverErr error
		cleanupErr bool
		wantEnds   int
		wantError  bool
	}{
		{name: "open parent", parents: `{"test":"parent-1"}`, wantEnds: 1},
		{name: "parent that is not open", parents: `{"test":"parent-2"}`},
		{name: "no annotation"},
		{name: "backend error", parents: `{"test":"parent-1"}`, recoverErr: errors.New("unavailable"), wantError: true},
		{name: "cleanup failure", parents: `{"test":"parent-1"}`, cleanupErr: true, wantEnds: 1, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			handler := newRecoveringHandler(open)
			handler.recoverErr = test.recoverErr
			handler.endBool = test.cleanupErr
			store := &fakeRunPluginOutputStoreWithError{}
			dispatcher, err := NewRunPluginDispatcherImpl([]RunPluginHandler{handler}, &fakeKubeClientProvider{}, store)
			require.NoError(t, err)
			execution := newFakeExecutionSpec()
			if test.parents != "" {
				execution.SetAnnotations(AnnotationKeyPluginParents, test.parents)
			}

			err = dispatcher.OnOrphanRemoved(context.Background(), "run-1", "ns1", execution)

			if test.wantError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Len(t, handler.ended, test.wantEnds)
			if test.wantEnds > 0 {
				require.Equal(t, string(model.RuntimeStateFailed), handler.ended[0].State)
				require.Equal(t, "parent-1", GetParentRunID(handler.ended[0].PluginsOutput["test"]))
			}
			require.Zero(t, store.callCount, "there is no run row to write the output to")
		})
	}
}

// Ending the parents closes their nested runs one by one and the Workflow is
// gone, so it gets its own budget whatever the lookup used.
func TestOnOrphanRemovedEndsParentsWithTheirOwnBudget(t *testing.T) {
	previous := orphanEndTimeout
	orphanEndTimeout = 2 * time.Second
	t.Cleanup(func() { orphanEndTimeout = previous })
	handler := newRecoveringHandler(map[string]*apiv2.PluginOutput{"parent-1": creationPluginOutput("parent-1")})
	handler.recoverDelay = 1200 * time.Millisecond
	execution := newFakeExecutionSpec()
	execution.SetAnnotations(AnnotationKeyPluginParents, `{"test":"parent-1"}`)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	require.NoError(t, newRecoveringDispatcher(t, handler).OnOrphanRemoved(ctx, "run-1", "ns1", execution))

	require.Len(t, handler.ended, 1)
	require.Greater(t, handler.endBudget, 1500*time.Millisecond)
}
