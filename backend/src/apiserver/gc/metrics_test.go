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
	"context"
	"fmt"
	"testing"

	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The metrics are process-wide, so tests compare values before and after.
type metricsSnapshot struct {
	archived, deleted, lastSuccess float64
	passes                         uint64
	errors, skips                  map[string]float64
}

func takeMetricsSnapshot(t *testing.T) metricsSnapshot {
	t.Helper()
	snapshot := metricsSnapshot{
		archived:    testutil.ToFloat64(runsArchived),
		deleted:     testutil.ToFloat64(runsDeleted),
		lastSuccess: testutil.ToFloat64(lastSuccess),
		errors:      map[string]float64{},
		skips:       map[string]float64{},
	}
	var histogram dto.Metric
	require.NoError(t, passDuration.Write(&histogram))
	snapshot.passes = histogram.GetHistogram().GetSampleCount()
	for _, pass := range []string{passArchive, passDelete} {
		snapshot.errors[pass] = testutil.ToFloat64(passErrors.WithLabelValues(pass))
	}
	for _, reason := range []string{skipConfigError, skipPrepareOnly, skipIndexPreparationFailed, skipIndexUnavailable} {
		snapshot.skips[reason] = testutil.ToFloat64(skippedPasses.WithLabelValues(reason))
	}
	return snapshot
}

// assertSkips checks that only the named reason changed, by one.
func assertSkips(t *testing.T, before, after metricsSnapshot, reason string) {
	t.Helper()
	for name, value := range after.skips {
		want := before.skips[name]
		if name == reason {
			want++
		}
		assert.Equal(t, want, value, "skip reason %q", name)
	}
}

func TestMetrics_ExportedBeforeAnyCollection(t *testing.T) {
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	series := map[string]int{}
	for _, family := range families {
		series[family.GetName()] = len(family.GetMetric())
	}
	for name, count := range map[string]int{
		"kfp_run_gc_runs_archived_total":            1,
		"kfp_run_gc_runs_deleted_total":             1,
		"kfp_run_gc_pass_errors_total":              2,
		"kfp_run_gc_skipped_passes_total":           4,
		"kfp_run_gc_pass_duration_seconds":          1,
		"kfp_run_gc_last_success_timestamp_seconds": 1,
		"kfp_run_gc_leader":                         1,
	} {
		assert.Equal(t, count, series[name], "series exported for %s", name)
	}
}

func TestMetrics_SuccessfulPass(t *testing.T) {
	resetGCConfig()
	defer resetGCConfig()
	viper.Set(common.RunsRetentionTime, "1h")
	viper.Set(common.ArchivedRunsRetentionTime, "1h")
	store := &fakeRunStore{archiveReturn: 3, deleteReturn: 2}
	collector := &RunGarbageCollector{runStore: store, nowFunc: func() int64 { return 1700000000 }}

	before := takeMetricsSnapshot(t)
	collector.collect(context.Background())
	after := takeMetricsSnapshot(t)

	assert.Equal(t, before.archived+3, after.archived)
	assert.Equal(t, before.deleted+2, after.deleted)
	assert.Equal(t, before.passes+1, after.passes)
	assert.Equal(t, float64(1700000000), after.lastSuccess)
	assert.Equal(t, before.errors, after.errors)
	assert.Equal(t, before.skips, after.skips)
}

func TestMetrics_BatchFailureIsNotSuccess(t *testing.T) {
	for _, pass := range []string{passArchive, passDelete} {
		t.Run(pass, func(t *testing.T) {
			resetGCConfig()
			defer resetGCConfig()
			viper.Set(common.RunsRetentionTime, "1h")
			viper.Set(common.ArchivedRunsRetentionTime, "1h")
			store := &fakeRunStore{archiveReturn: 4, deleteReturn: 5}
			if pass == passArchive {
				store.archiveErr = fmt.Errorf("db connection lost")
			} else {
				store.deleteErr = fmt.Errorf("db connection lost")
			}
			collector := &RunGarbageCollector{runStore: store, nowFunc: func() int64 { return 1800000000 }}
			lastSuccess.Set(42)

			before := takeMetricsSnapshot(t)
			collector.collect(context.Background())
			after := takeMetricsSnapshot(t)

			assert.Equal(t, before.errors[pass]+1, after.errors[pass])
			assert.Equal(t, before.passes+1, after.passes, "a completed pass is timed even with errors")
			assert.Equal(t, float64(42), after.lastSuccess, "a pass with a failed batch is not a success")
			if pass == passArchive {
				assert.Equal(t, before.deleted+5, after.deleted, "the delete pass still runs and is counted")
			} else {
				assert.Equal(t, before.archived+4, after.archived)
			}
		})
	}
}

func TestMetrics_SkipReasons(t *testing.T) {
	for _, test := range []struct {
		name   string
		reason string
		setup  func(*RunGarbageCollector)
		cycle  bool
	}{
		{reason: skipPrepareOnly, setup: func(*RunGarbageCollector) { viper.Set(common.RunsGCIndexPrepareOnly, true) }},
		{reason: skipConfigError, setup: func(*RunGarbageCollector) { viper.Set(common.RunsGCIndexPrepareOnly, "tru") }},
		{reason: skipConfigError, cycle: true, setup: func(c *RunGarbageCollector) {
			viper.Set(common.RunsGCIndexPrepareOnly, "tru")
			c.indexPrepare = func(context.Context) (bool, error) { return false, nil }
		}},
		{reason: skipIndexUnavailable, setup: func(c *RunGarbageCollector) { c.indexReady = func() bool { return false } }},
		{reason: skipIndexPreparationFailed, cycle: true, setup: func(c *RunGarbageCollector) {
			c.indexPrepare = func(context.Context) (bool, error) { return false, fmt.Errorf("metadata lock unavailable") }
		}},
		{name: "config_error/build_timeout", reason: skipConfigError, cycle: true, setup: func(c *RunGarbageCollector) {
			viper.Set(common.RunsGCIndexBuildTimeout, "tru")
			c.indexPrepare = func(context.Context) (bool, error) {
				_, err := common.GetRunsGCIndexBuildTimeout()
				return false, err
			}
		}},
	} {
		name := test.name
		if name == "" {
			name = test.reason
			if test.cycle {
				name += "/runCycle"
			}
		}
		t.Run(name, func(t *testing.T) {
			resetGCConfig()
			defer resetGCConfig()
			viper.Set(common.RunsRetentionTime, "1h")
			store := &fakeRunStore{}
			collector := &RunGarbageCollector{runStore: store, nowFunc: func() int64 { return 1000000 }}
			test.setup(collector)

			before := takeMetricsSnapshot(t)
			if test.cycle {
				collector.runCycle(context.Background(), &indexPreparationState{})
			} else {
				collector.collect(context.Background())
			}
			after := takeMetricsSnapshot(t)

			assertSkips(t, before, after, test.reason)
			assert.Zero(t, store.archiveCalls)
			assert.Equal(t, before.passes, after.passes)
			assert.Equal(t, before.lastSuccess, after.lastSuccess)
		})
	}
}

func TestMetrics_InterruptedPassCountsPauseOnly(t *testing.T) {
	resetGCConfig()
	defer resetGCConfig()
	viper.Set(common.RunsRetentionTime, "1h")
	batch := int64(common.GetRunsGCBatchSize())
	// A full batch makes the drain continue; the reload pauses it before the next.
	store := &fakeRunStore{archiveReturn: batch, afterBatch: func() { viper.Set(common.RunsGCIndexPrepareOnly, true) }}
	collector := &RunGarbageCollector{runStore: store, nowFunc: func() int64 { return 1000000 }}
	lastSuccess.Set(42)

	before := takeMetricsSnapshot(t)
	collector.collect(context.Background())
	after := takeMetricsSnapshot(t)

	assertSkips(t, before, after, skipPrepareOnly)
	assert.Equal(t, before.archived+float64(batch), after.archived, "completed batches are still counted")
	assert.Equal(t, before.passes, after.passes, "an interrupted pass is not timed")
	assert.Equal(t, float64(42), after.lastSuccess, "an interrupted pass is not a success")
}

func TestMetrics_CancellationIsNotASkip(t *testing.T) {
	resetGCConfig()
	defer resetGCConfig()
	viper.Set(common.RunsRetentionTime, "1h")
	collector := &RunGarbageCollector{runStore: &fakeRunStore{}, nowFunc: func() int64 { return 1000000 }}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	before := takeMetricsSnapshot(t)
	collector.collect(ctx)
	after := takeMetricsSnapshot(t)

	assert.Equal(t, before.skips, after.skips)
	assert.Equal(t, before.passes, after.passes)
}

func TestMetrics_CancellationBetweenDeleteBatchesIsNotASkip(t *testing.T) {
	resetGCConfig()
	defer resetGCConfig()
	viper.Set(common.ArchivedRunsRetentionTime, "1h")
	batch := int64(common.GetRunsGCBatchSize())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := &fakeRunStore{deleteReturn: batch, afterBatch: cancel}
	collector := &RunGarbageCollector{runStore: store, nowFunc: func() int64 { return 1000000 }}
	lastSuccess.Set(42)

	before := takeMetricsSnapshot(t)
	collector.collect(ctx)
	after := takeMetricsSnapshot(t)

	assert.Equal(t, 1, store.deleteCalls)
	assert.Equal(t, before.deleted+float64(batch), after.deleted, "completed batches are still counted")
	assert.Equal(t, before.skips, after.skips)
	assert.Equal(t, before.passes, after.passes, "an interrupted pass is not timed")
	assert.Equal(t, float64(42), after.lastSuccess, "an interrupted pass is not a success")
}

func TestMetrics_LaterBatchFailureIsNotSuccess(t *testing.T) {
	resetGCConfig()
	defer resetGCConfig()
	viper.Set(common.RunsRetentionTime, "1h")
	batch := int64(common.GetRunsGCBatchSize())
	store := &fakeRunStore{archiveReturnSequence: []int64{batch}}
	store.afterBatch = func() { store.archiveErr = fmt.Errorf("db connection lost") }
	collector := &RunGarbageCollector{runStore: store, nowFunc: func() int64 { return 1800000000 }}
	lastSuccess.Set(42)

	before := takeMetricsSnapshot(t)
	collector.collect(context.Background())
	after := takeMetricsSnapshot(t)

	assert.Equal(t, 2, store.archiveCalls)
	assert.Equal(t, before.archived+float64(batch), after.archived, "batches before the failure are still counted")
	assert.Equal(t, before.errors[passArchive]+1, after.errors[passArchive])
	assert.Equal(t, before.passes+1, after.passes, "a completed pass is timed even with errors")
	assert.Equal(t, float64(42), after.lastSuccess, "a pass with a failed batch is not a success")
}

func TestMetrics_IntentionalWaitsAreNotSkips(t *testing.T) {
	for name, retention := range map[string]string{
		"wait after index preparation": "1h",
		"retention cleared at runtime": "",
	} {
		t.Run(name, func(t *testing.T) {
			resetGCConfig()
			defer resetGCConfig()
			viper.Set(common.RunsRetentionTime, retention)
			store := &fakeRunStore{}
			collector := &RunGarbageCollector{
				runStore:     store,
				nowFunc:      func() int64 { return 1000000 },
				indexPrepare: func(context.Context) (bool, error) { return true, nil },
			}

			before := takeMetricsSnapshot(t)
			collector.runCycle(context.Background(), &indexPreparationState{})
			after := takeMetricsSnapshot(t)

			assert.Equal(t, before.skips, after.skips)
			assert.Equal(t, before.passes, after.passes)
			assert.Zero(t, store.archiveCalls)
		})
	}
}

func TestMetrics_LeaderGaugeClearsOnLeaseLossWhileBatchDrains(t *testing.T) {
	resetGCConfig()
	defer resetGCConfig()
	viper.Set(common.RunsRetentionTime, "1h")
	store := &blockingRunStore{archiveStarted: make(chan struct{}), releaseArchive: make(chan struct{})}
	collector := &RunGarbageCollector{runStore: store, nowFunc: func() int64 { return 1000000 }}
	electionCtx, cancelElection := context.WithCancel(context.Background())
	defer cancelElection()
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	lifecycle := newLeaderLifecycle(context.Background(), electionCtx, cancelElection, collector.runLoop)

	callbackDone := make(chan struct{})
	go func() {
		defer close(callbackDone)
		lifecycle.onStartedLeading(leaderCtx)
	}()
	requireSignal(t, store.archiveStarted, "collection did not reach the blocking store")
	require.Equal(t, float64(1), testutil.ToFloat64(leader))

	// Simulate client-go losing the lease while the batch is still running.
	cancelLeader()
	lifecycle.onStoppedLeading()
	assert.Zero(t, testutil.ToFloat64(leader), "a replica that lost the lease must not report leadership while draining")

	close(store.releaseArchive)
	requireSignal(t, callbackDone, "collection callback did not drain")
	assert.Zero(t, testutil.ToFloat64(leader))
}

func TestMetrics_LeaderGaugeFollowsCollectionLoop(t *testing.T) {
	resetGCConfig()
	defer resetGCConfig()
	viper.Set(common.RunsGCIndexPrepareOnly, true)
	ctx, cancel := context.WithCancel(context.Background())
	var duringLoop float64
	collector := &RunGarbageCollector{runStore: &fakeRunStore{}, indexPrepare: func(context.Context) (bool, error) {
		duringLoop = testutil.ToFloat64(leader)
		cancel()
		return false, nil
	}}

	require.Zero(t, testutil.ToFloat64(leader))
	collector.runLoop(ctx)

	assert.Equal(t, float64(1), duringLoop, "the leader reports 1 while collecting")
	assert.Zero(t, testutil.ToFloat64(leader), "the gauge returns to 0 when the loop ends")
}
