// Copyright 2026 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !mlmd_migration_test

package mlmd

// CutoverEnabled permits legacy migration writes in disposable rehearsal builds.
const CutoverEnabled = false
