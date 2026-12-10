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

package kfpruntime

import "os"

// lockExclusively reports the lock as taken by this process: on platforms
// without advisory file locks nothing excludes a second worker.
func lockExclusively(*os.File) (bool, error) {
	return true, nil
}

// lockShared reports the lock as taken: see lockExclusively.
func lockShared(*os.File) (bool, error) {
	return true, nil
}
