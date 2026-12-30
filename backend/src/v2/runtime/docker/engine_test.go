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

package docker

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubeflow/pipelines/backend/src/v2/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testImage must already be present or pullable on the Docker host.
const testImage = "busybox:1.37"

// requireDockerEnv makes a missing daemon fail these tests instead of skipping.
const requireDockerEnv = "KFP_REQUIRE_DOCKER"

// newTestEngine returns an Engine and an identity whose container is removed
// after the test.
func newTestEngine(t *testing.T) (*Engine, runtime.TaskAttemptIdentity) {
	t.Helper()
	engine := NewEngine("docker")
	if err := engine.Check(context.Background()); err != nil {
		if os.Getenv(requireDockerEnv) != "" {
			t.Fatalf("%s is set: %v", requireDockerEnv, err)
		}
		t.Skipf("skipping: %v", err)
	}
	identity := runtime.TaskAttemptIdentity{RunID: uuid.NewString(), TaskID: uuid.NewString(), AttemptID: uuid.NewString()}
	t.Cleanup(func() {
		state, err := engine.Find(context.Background(), identity)
		require.NoError(t, err)
		if state != nil {
			require.NoError(t, engine.Remove(context.Background(), state.ID))
		}
	})
	return engine, identity
}

// The image comes from the pipeline, so it must never be read as an option.
func TestEngine_RefusesAnImageThatIsAnOption(t *testing.T) {
	engine := NewEngine("docker")
	engine.run = func(_ context.Context, _ []string, _, _ io.Writer, args ...string) error {
		assert.NotEqual(t, "create", args[0], "docker was called with %q", args)
		return nil
	}
	_, err := engine.Create(context.Background(), ContainerSpec{
		Identity: runtime.TaskAttemptIdentity{RunID: "run", TaskID: "task", AttemptID: "attempt"},
		Image:    "--volume=/:/host",
		Command:  []string{"cat", testImage, "/host/etc/hosts"},
	})
	require.ErrorContains(t, err, `"--volume=/:/host" is not an image`)
}

func TestEngine_RunsAnAttemptOnce(t *testing.T) {
	ctx := context.Background()
	engine, identity := newTestEngine(t)
	outputs := t.TempDir()
	spec := ContainerSpec{
		Identity: identity,
		Image:    testImage,
		Command:  []string{"sh", "-c", `echo "to stdout"; echo "to stderr" >&2; printf '%s' "$GREETING" > /outputs/greeting; echo ran >> /outputs/runs`},
		Env:      map[string]string{"GREETING": "hello\nworld"},
		Mounts:   []Mount{{HostPath: outputs, ContainerPath: "/outputs"}},
	}

	created, err := engine.Create(ctx, spec)
	require.NoError(t, err)
	assert.Equal(t, statusCreated, created.Status)
	assert.Equal(t, identity, created.Identity)

	// The same attempt finds its container again.
	again, err := engine.Create(ctx, spec)
	require.NoError(t, err)
	assert.Equal(t, created.ID, again.ID)

	require.NoError(t, engine.Start(ctx, created.ID))
	finished, err := engine.Wait(ctx, created.ID)
	require.NoError(t, err)
	assert.True(t, finished.Finished())
	assert.Zero(t, finished.ExitCode)

	written, err := os.ReadFile(filepath.Join(outputs, "greeting"))
	require.NoError(t, err)
	assert.Equal(t, "hello\nworld", string(written))

	var logs bytes.Buffer
	require.NoError(t, engine.Logs(ctx, created.ID, false, &logs))
	assert.Contains(t, logs.String(), "to stdout")
	assert.Contains(t, logs.String(), "to stderr")

	// Docker would rerun an exited container; the engine must refuse.
	require.ErrorContains(t, engine.Start(ctx, created.ID), "already started")
	runs, err := os.ReadFile(filepath.Join(outputs, "runs"))
	require.NoError(t, err)
	assert.Equal(t, "ran\n", string(runs), "the command ran exactly once")

	require.NoError(t, engine.Remove(ctx, created.ID))
	require.NoError(t, engine.Remove(ctx, created.ID), "removing twice succeeds")
	gone, err := engine.Find(ctx, identity)
	require.NoError(t, err)
	assert.Nil(t, gone)
}

func TestEngine_ReportsNonzeroExit(t *testing.T) {
	ctx := context.Background()
	engine, identity := newTestEngine(t)
	created, err := engine.Create(ctx, ContainerSpec{Identity: identity, Image: testImage, Command: []string{"sh", "-c", "exit 3"}})
	require.NoError(t, err)
	require.NoError(t, engine.Start(ctx, created.ID))

	finished, err := engine.Wait(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, 3, finished.ExitCode)
	assert.False(t, finished.OOMKilled)
}

func TestEngine_CancelingWaitLeavesTheContainerRunning(t *testing.T) {
	engine, identity := newTestEngine(t)
	created, err := engine.Create(context.Background(), ContainerSpec{Identity: identity, Image: testImage, Command: []string{"sleep", "300"}})
	require.NoError(t, err)
	require.NoError(t, engine.Start(context.Background(), created.ID))

	observing, stopObserving := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer stopObserving()
	_, err = engine.Wait(observing, created.ID)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	// A restarted worker finds the same attempt by its labels alone.
	recovered, err := engine.Find(context.Background(), identity)
	require.NoError(t, err)
	require.NotNil(t, recovered)
	assert.Equal(t, created.ID, recovered.ID)
	assert.Equal(t, statusRunning, recovered.Status)

	require.NoError(t, engine.Stop(context.Background(), created.ID, time.Second))
	stopped, err := engine.Inspect(context.Background(), created.ID)
	require.NoError(t, err)
	require.NotNil(t, stopped)
	assert.True(t, stopped.Finished())
	require.NoError(t, engine.Stop(context.Background(), created.ID, time.Second), "stopping twice succeeds")
}

func TestEngine_EmptyDirectoryRemovesWhatAContainerLeft(t *testing.T) {
	ctx := context.Background()
	engine, identity := newTestEngine(t)
	staging := t.TempDir()
	created, err := engine.Create(ctx, ContainerSpec{
		Identity: identity,
		Image:    testImage,
		// Nested, hidden and private directories.
		Command: []string{"sh", "-c", "mkdir -p /out/model/weights /out/.cache /out/private && echo w > /out/model/weights/part-0 && echo c > /out/.cache/entry && echo p > /out/private/data && chmod 700 /out/private"},
		Mounts:  []Mount{{HostPath: staging, ContainerPath: "/out"}},
	})
	require.NoError(t, err)
	assert.Equal(t, testImage, created.Image)
	require.NoError(t, engine.Start(ctx, created.ID))
	finished, err := engine.Wait(ctx, created.ID)
	require.NoError(t, err)
	require.Zero(t, finished.ExitCode)

	require.NoError(t, engine.EmptyDirectory(ctx, created.Image, staging))

	remaining, err := os.ReadDir(staging)
	require.NoError(t, err)
	assert.Empty(t, remaining)
	_, err = os.Stat(staging)
	require.NoError(t, err, "the directory itself is left for its owner to remove")
}

// An unquoted comma in a path could mount a different host directory.
func TestEngine_MountsPathsWithCommasAsTheyAre(t *testing.T) {
	ctx := context.Background()
	engine, identity := newTestEngine(t)
	intended := filepath.Join(t.TempDir(), "a,source=", "b")
	require.NoError(t, os.MkdirAll(intended, 0o777))
	require.NoError(t, os.Chmod(intended, 0o777))

	created, err := engine.Create(ctx, ContainerSpec{
		Identity: identity,
		Image:    testImage,
		Command:  []string{"sh", "-c", `echo written > "/out,put/file"`},
		Mounts:   []Mount{{HostPath: intended, ContainerPath: "/out,put"}},
	})
	require.NoError(t, err, "a path with a comma could not be mounted")
	require.NoError(t, engine.Start(ctx, created.ID))
	finished, err := engine.Wait(ctx, created.ID)
	require.NoError(t, err)
	require.Zero(t, finished.ExitCode)
	content, err := os.ReadFile(filepath.Join(intended, "file"))
	require.NoError(t, err, "the directory that was mounted is not the one that was asked for")
	assert.Equal(t, "written\n", string(content))

	require.NoError(t, engine.EmptyDirectory(ctx, testImage, intended))
	assert.NoFileExists(t, filepath.Join(intended, "file"))
}

// A component's environment must not affect this process's Docker CLI.
func TestEngine_AComponentsEnvironmentReachesTheContainerOnly(t *testing.T) {
	ctx := context.Background()
	engine, identity := newTestEngine(t)
	shared := t.TempDir()
	require.NoError(t, os.Chmod(shared, 0o777))
	values := map[string]string{
		// These would point the CLI at a missing daemon and configuration.
		"DOCKER_HOST":   "tcp://127.0.0.1:1",
		"DOCKER_CONFIG": "/nonexistent",
		"GREETING":      `it's "quoted" # and no comment, with a trailing space `,
		"EMPTY":         "",
		"TWO_LINES":     "first\nsecond",
	}
	created, err := engine.Create(ctx, ContainerSpec{
		Identity: identity,
		Image:    testImage,
		Command: []string{"sh", "-c", `for name in DOCKER_HOST DOCKER_CONFIG GREETING EMPTY TWO_LINES; do
  eval "printf '%s' \"\$$name\"" > "/shared/$name"
done`},
		Env:    values,
		Mounts: []Mount{{HostPath: shared, ContainerPath: "/shared"}},
	})
	require.NoError(t, err, "the component's environment changed where the Docker CLI looks for its daemon")
	require.NoError(t, engine.Start(ctx, created.ID))
	finished, err := engine.Wait(ctx, created.ID)
	require.NoError(t, err)
	require.Zero(t, finished.ExitCode)
	for name, want := range values {
		got, err := os.ReadFile(filepath.Join(shared, name))
		require.NoError(t, err, name)
		assert.Equal(t, want, string(got), name)
	}

	_, err = engine.Create(ctx, ContainerSpec{Identity: identity, Image: testImage, Command: []string{"true"}, Env: map[string]string{"A=B": "x"}})
	require.NoError(t, err, "the container of this attempt exists already and is returned")
	other := identity
	other.AttemptID = identity.AttemptID + "-other"
	_, err = engine.Create(ctx, ContainerSpec{Identity: other, Image: testImage, Command: []string{"true"}, Env: map[string]string{"A=B": "x"}})
	require.ErrorContains(t, err, "is not the name of an environment variable")
}

func TestEngine_AValueOfSeveralLinesIsNotAnArgument(t *testing.T) {
	t.Setenv("KFP_TEST_INHERITED", "the worker's own")
	identity := runtime.TaskAttemptIdentity{RunID: "run", TaskID: "task", AttemptID: "attempt"}
	const key = "-----BEGIN PRIVATE KEY-----\nc2VjcmV0\n-----END PRIVATE KEY-----"
	var createArgs, createEnv []string
	engine := &Engine{run: func(_ context.Context, env []string, stdout, _ io.Writer, args ...string) error {
		if args[0] == "create" {
			createArgs, createEnv = args, env
		}
		return nil
	}}

	// No container is found afterwards, which is not what is examined here.
	_, _ = engine.Create(context.Background(), ContainerSpec{
		Identity: identity,
		Image:    testImage,
		Command:  []string{"true"},
		Env:      map[string]string{"PRIVATE_KEY": key, "ONE_LINE": "plain"},
	})
	require.NotEmpty(t, createArgs, "the container must be created")
	for _, argument := range createArgs {
		assert.NotContains(t, argument, "c2VjcmV0", "a value must not be readable in the process list")
	}
	assert.Contains(t, createArgs, "PRIVATE_KEY", "the CLI is told the name, and reads the value from its environment")
	assert.Equal(t, []string{"PRIVATE_KEY=" + key}, createEnv)

	// A name that the CLI reads itself cannot travel that way.
	for _, name := range []string{"DOCKER_HOST", "docker_config", "PATH", "LD_PRELOAD", "KFP_TEST_INHERITED"} {
		createArgs = nil
		_, err := engine.Create(context.Background(), ContainerSpec{
			Identity: identity, Image: testImage, Command: []string{"true"},
			Env: map[string]string{name: "one\ntwo"},
		})
		require.ErrorContains(t, err, "the Docker CLI reads a variable of this name itself", name)
		assert.Empty(t, createArgs, "nothing is created for %s", name)
	}
}

func TestMountOption(t *testing.T) {
	option, err := mountOption("type=bind", "source=/plain/path", "target=/in", "readonly")
	require.NoError(t, err)
	assert.Equal(t, "type=bind,source=/plain/path,target=/in,readonly", option, "ordinary paths are passed as before")

	option, err = mountOption("type=bind", `source=/s3/b/a,source=/etc`, `target=/say "hi"`)
	require.NoError(t, err)
	assert.Equal(t, `type=bind,"source=/s3/b/a,source=/etc","target=/say ""hi"""`, option)

	_, err = mountOption("type=bind", "source=/a\nb")
	require.ErrorContains(t, err, "line break")
}

func TestEngine_MissingContainer(t *testing.T) {
	ctx := context.Background()
	engine, identity := newTestEngine(t)

	found, err := engine.Find(ctx, identity)
	require.NoError(t, err)
	assert.Nil(t, found)
	inspected, err := engine.Inspect(ctx, "kfp-"+identity.AttemptID)
	require.NoError(t, err)
	assert.Nil(t, inspected)
	require.ErrorContains(t, engine.Start(ctx, "kfp-"+identity.AttemptID), "does not exist")
}

func TestEngine_CreateRejectsIncompleteSpec(t *testing.T) {
	engine := &Engine{run: func(context.Context, []string, io.Writer, io.Writer, ...string) error {
		t.Fatal("the Docker CLI must not run for an invalid spec")
		return nil
	}}
	identity := runtime.TaskAttemptIdentity{RunID: "run", TaskID: "task", AttemptID: "attempt"}

	_, err := engine.Create(context.Background(), ContainerSpec{Image: testImage, Command: []string{"true"}})
	require.ErrorContains(t, err, "is incomplete")
	_, err = engine.Create(context.Background(), ContainerSpec{Identity: identity, Command: []string{"true"}})
	require.ErrorContains(t, err, "needs an image and a command")
	_, err = engine.Create(context.Background(), ContainerSpec{Identity: identity, Image: testImage})
	require.ErrorContains(t, err, "needs an image and a command")
}

func TestTailBuffer_KeepsOnlyTheEnd(t *testing.T) {
	buffer := &tailBuffer{limit: 8}
	for _, chunk := range []string{"0123", "4567", "89ab"} {
		_, err := buffer.Write([]byte(chunk))
		require.NoError(t, err)
	}
	assert.Equal(t, "456789ab", string(buffer.data))
	assert.False(t, strings.Contains(string(buffer.data), "0123"))
}
