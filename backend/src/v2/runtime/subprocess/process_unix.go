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

//go:build unix

package subprocess

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const processGroupsSupported = true

// processIdentity identifies a process group. The start time guards against
// reused IDs.
type processIdentity struct {
	// PID is the ID of the group's first process, and of the group.
	PID int `json:"pid"`
	// StartedAt is the process's start time, or "" if unknown.
	StartedAt string `json:"startedAt,omitempty"`
}

// startTime returns a process's start time as printed by ps, or "".
func startTime(pid int) string {
	output, err := exec.Command("ps", "-o", "lstart=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(output))
}

// startInOwnGroup starts command in a new process group, so that it can be
// ended with its children and does not get the worker's signals.
func startInOwnGroup(command *exec.Cmd) (processIdentity, error) {
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := command.Start(); err != nil {
		return processIdentity{}, err
	}
	return processIdentity{PID: command.Process.Pid, StartedAt: startTime(command.Process.Pid)}, nil
}

// outcomeOf translates what Wait returned for an attempt's process.
func outcomeOf(waitError error) outcome {
	if waitError == nil {
		return outcome{}
	}
	var exit *exec.ExitError
	if errors.As(waitError, &exit) {
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return outcome{ExitCode: -1, Signal: status.Signal().String()}
		}
		return outcome{ExitCode: exit.ExitCode()}
	}
	return outcome{ExitCode: -1, Signal: waitError.Error()}
}

type groupStatus int

const (
	// groupGone: no process of the group exists.
	groupGone groupStatus = iota
	// groupVerified: the recorded process leads the group.
	groupVerified
	// groupUnverified: the group exists but may not be the recorded one.
	groupUnverified
)

func groupAlive(pid int) bool {
	// Signal 0 only checks for existence. EPERM still means that it exists.
	err := syscall.Kill(-pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// groupState reports whether the recorded process group still exists.
func groupState(process processIdentity) groupStatus {
	if !groupAlive(process.PID) {
		return groupGone
	}
	if process.StartedAt != "" && startTime(process.PID) == process.StartedAt {
		return groupVerified
	}
	return groupUnverified
}

// endGroup ends the process group, killing it after grace, and returns once it
// is gone. ended, if set, is closed when the first process is reaped.
func endGroup(ctx context.Context, process processIdentity, grace time.Duration, ended <-chan struct{}) error {
	gone := func(wait time.Duration) bool {
		deadline := time.Now().Add(wait)
		for {
			if ended != nil {
				select {
				case <-ended:
					// Its children may still be ending.
					ended = nil
				default:
				}
			}
			if ended == nil && !groupAlive(process.PID) {
				return true
			}
			if time.Now().After(deadline) || ctx.Err() != nil {
				return false
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	if gone(0) {
		return nil
	}
	if err := syscall.Kill(-process.PID, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("failed to signal process group %d: %w", process.PID, err)
	}
	if gone(grace) {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := syscall.Kill(-process.PID, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("failed to kill process group %d: %w", process.PID, err)
	}
	if gone(5 * time.Second) {
		return nil
	}
	return fmt.Errorf("process group %d is still running after it was killed", process.PID)
}
