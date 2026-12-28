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

package main

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLeaderElectionEnabled(t *testing.T) {
	tests := []struct {
		value       string
		wantEnabled bool
		wantError   bool
	}{
		{value: "", wantEnabled: false},
		{value: "false", wantEnabled: false},
		{value: "true", wantEnabled: true},
		{value: "TRUE", wantEnabled: true},
		{value: "yes", wantError: true},
	}
	for _, test := range tests {
		t.Run("value="+test.value, func(t *testing.T) {
			enabled, parseError := leaderElectionEnabled(test.value)
			if test.wantError {
				assert.ErrorContains(t, parseError, "set it to \"true\" or \"false\"")
				return
			}
			assert.NoError(t, parseError)
			assert.Equal(t, test.wantEnabled, enabled)
		})
	}
}

func TestGracePeriodFromSeconds(t *testing.T) {
	flagNames := []string{
		imagePullFailureGracePeriodInSecFlagName,
		unschedulableGracePeriodInSecFlagName,
	}
	tests := []struct {
		name    string
		seconds int64
		want    time.Duration
		wantErr bool
	}{
		{name: "negative is rejected", seconds: -1, wantErr: true},
		{name: "zero means immediate", seconds: 0, want: 0},
		{name: "typical value", seconds: 300, want: 300 * time.Second},
		{name: "largest whole-second duration", seconds: 9223372036, want: 9223372036 * time.Second},
		{name: "one past the largest overflows", seconds: 9223372037, wantErr: true},
		{name: "max int64 is rejected", seconds: 1<<63 - 1, wantErr: true},
	}
	for _, flagName := range flagNames {
		for _, test := range tests {
			t.Run(flagName+"/"+test.name, func(t *testing.T) {
				got, err := gracePeriodFromSeconds(flagName, test.seconds)
				if test.wantErr {
					require.Error(t, err)
					assert.Contains(t, err.Error(), fmt.Sprintf("--%s=%d", flagName, test.seconds))
					return
				}
				require.NoError(t, err)
				assert.Equal(t, test.want, got)
				assert.GreaterOrEqual(t, int64(got), int64(0))
			})
		}
	}
}
