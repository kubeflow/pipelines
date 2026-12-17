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

// processIdentity names an attempt's process group durably. A process ID
// alone is reused by the operating system; with the time the process started
// it is not.
type processIdentity struct {
	// PID is the ID of the group's first process, and of the group.
	PID int `json:"pid"`
	// StartedAt is that process's start time as the operating system reports
	// it, or "" when it could not be read.
	StartedAt string `json:"startedAt,omitempty"`
}

// startTime returns when a process started, as "ps" prints it, or "" when
// the process does not exist or cannot be inspected.
func startTime(pid int) string {
	output, err := exec.Command("ps", "-o", "lstart=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(output))
}

// startInOwnGroup starts command as the first process of a new process
// group, so that it and everything it starts can be ended together and a
// signal sent to the worker's own group does not reach them.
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
	// groupVerified: the group exists and its first process is the recorded
	// one.
	groupVerified
	// groupUnverified: processes with the group's ID exist, but they cannot
	// be shown to be the recorded ones.
	groupUnverified
)

func groupAlive(pid int) bool {
	// Signal 0 checks for existence without signaling. A group this user may
	// not signal still exists.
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

// endGroup asks the process group to end, kills it after the grace period,
// and returns once it is gone. ended, when not nil, is closed as soon as the
// group's first process has been reaped.
func endGroup(ctx context.Context, process processIdentity, grace time.Duration, ended <-chan struct{}) error {
	gone := func(wait time.Duration) bool {
		deadline := time.Now().Add(wait)
		for {
			if ended != nil {
				select {
				case <-ended:
					// The first process is reaped; what it started may
					// still be ending.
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
