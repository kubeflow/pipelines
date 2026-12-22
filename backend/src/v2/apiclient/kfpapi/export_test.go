// Copyright 2026 The Kubeflow Authors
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

package kfpapi

// Exports the disruption harness to the external kfpapi_test package. Only an
// external test package can import the API server packages, which import this
// one.

import (
	"testing"

	"github.com/kubeflow/pipelines/backend/src/v2/apiclient"
)

type (
	FaultController      = faultController
	DisruptableAPIServer = disruptableAPIServer
)

const (
	OutcomeDropped = outcomeDropped
	OutcomeOK      = outcomeOK
)

const SignalTimeout = signalTimeout

var (
	NewFaultController = newFaultController
	DropResponseRule   = dropResponseRule
	StartAPIServer     = startAPIServer
	WaitConnReady      = waitConnReady
)

func (f *faultController) AttemptsFor(method string) int { return f.attemptsFor(method) }

func (f *faultController) OutcomesFor(method string) []string { return f.outcomesFor(method) }

func (s *disruptableAPIServer) Addr() string { return s.addr }

func (s *disruptableAPIServer) Stop(t *testing.T) { s.stop(t) }

// NewDisruptionAPI connects the real runtime client with retry backoff skipped.
func NewDisruptionAPI(t *testing.T, addr string) (*apiclient.Client, API) {
	t.Helper()
	policy := disruptionPolicy()
	return newDisruptionAPI(t, addr, policy, immediateBackoff(t, policy.MaxAttempts).env())
}
