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

package gc

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

const (
	passArchive = "archive"
	passDelete  = "delete"

	skipConfigError            = "config_error"
	skipPrepareOnly            = "prepare_only"
	skipIndexPreparationFailed = "index_preparation_failed"
	skipIndexUnavailable       = "index_unavailable"
)

// The metrics are registered when the package is imported, so they are
// exported at zero on replicas that never collect, including installations
// with retention disabled.
var (
	runsArchived = promauto.NewCounter(prometheus.CounterOpts{
		Name: "kfp_run_gc_runs_archived_total",
		Help: "Runs moved to archived by the run GC archive pass.",
	})
	runsDeleted = promauto.NewCounter(prometheus.CounterOpts{
		Name: "kfp_run_gc_runs_deleted_total",
		Help: "Archived runs deleted by the run GC delete pass.",
	})
	passErrors = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kfp_run_gc_pass_errors_total",
		Help: "Run GC batches that failed, by pass.",
	}, []string{"pass"})
	skippedPasses = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kfp_run_gc_skipped_passes_total",
		Help: "Run GC collection passes not run or interrupted, by reason.",
	}, []string{"reason"})
	passDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "kfp_run_gc_pass_duration_seconds",
		Help:    "Time spent on a run GC collection pass that ran to completion.",
		Buckets: []float64{0.1, 1, 10, 60, 300, 900, 1800, 3600, 7200, 14400},
	})
	lastSuccess = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "kfp_run_gc_last_success_timestamp_seconds",
		Help: "Unix time of the last run GC pass in which every enabled batch succeeded; 0 until one does on this replica.",
	})
	leader = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "kfp_run_gc_leader",
		Help: "1 while this replica holds the run GC lease and collects, 0 otherwise.",
	})
)

func init() {
	// Export every label value at zero so rate() and absence checks work
	// before the first failure or skip.
	for _, pass := range []string{passArchive, passDelete} {
		passErrors.WithLabelValues(pass)
	}
	for _, reason := range []string{skipConfigError, skipPrepareOnly, skipIndexPreparationFailed, skipIndexUnavailable} {
		skippedPasses.WithLabelValues(reason)
	}
}
