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

//go:build !unix

package subprocess

import (
	"context"
	"errors"
	"os/exec"
	"time"
)

// The subprocess executor ends a task by its process group, which this
// operating system does not have. CheckRequirements reports that, so none of
// the functions below is reached with a running task.
const processGroupsSupported = false

var errUnsupported = errors.New("the subprocess executor is not available on this operating system")

type processIdentity struct {
	PID       int    `json:"pid"`
	StartedAt string `json:"startedAt,omitempty"`
}

func startInOwnGroup(*exec.Cmd) (processIdentity, error) { return processIdentity{}, errUnsupported }

func outcomeOf(error) outcome { return outcome{ExitCode: -1} }

type groupStatus int

const (
	groupGone groupStatus = iota
	groupVerified
	groupUnverified
)

func groupState(processIdentity) groupStatus { return groupUnverified }

func endGroup(context.Context, processIdentity, time.Duration, <-chan struct{}) error {
	return errUnsupported
}
