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

// Package gc implements background garbage collection for expired pipeline runs.
package gc

import (
	"context"
	"os"
	"sync"
	"time"

	"github.com/golang/glog"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common"
	"github.com/kubeflow/pipelines/backend/src/apiserver/storage"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

const (
	leaseName  = "kfp-apiserver-gc"
	drainPause = 100 * time.Millisecond
	// reelectionBackoff is how long a replica waits before re-entering the
	// election after LeaderElector.Run returns (e.g. after a lost lease).
	reelectionBackoff = 5 * time.Second
)

type RunGarbageCollector struct {
	runStore  storage.RunStoreInterface
	clientset kubernetes.Interface
	namespace string
	nowFunc   func() int64
	// indexReady reports whether both retention indexes exist and are usable.
	// It is re-evaluated on every collection pass, independently of background
	// preparation. A nil checker means "always ready" (tests).
	indexReady   func() bool
	indexPrepare func(context.Context) (bool, error)
}

// leaderLifecycle keeps lease renewal active until a graceful shutdown has
// drained the current collection. Its state also distinguishes that path from
// an unexpected lease loss, after which Start re-enters the election.
type leaderLifecycle struct {
	shutdownCtx    context.Context
	electionCtx    context.Context
	cancelElection context.CancelFunc
	runLoop        func(context.Context)

	mu               sync.Mutex
	callbackStarted  bool
	callbackDone     chan struct{}
	cancelCollection context.CancelFunc
	gracefulStop     bool
}

func newLeaderLifecycle(
	shutdownCtx context.Context,
	electionCtx context.Context,
	cancelElection context.CancelFunc,
	runLoop func(context.Context),
) *leaderLifecycle {
	return &leaderLifecycle{
		shutdownCtx:    shutdownCtx,
		electionCtx:    electionCtx,
		cancelElection: cancelElection,
		runLoop:        runLoop,
	}
}

func (l *leaderLifecycle) onShutdown() {
	l.mu.Lock()
	if l.callbackStarted {
		l.cancelCollection()
		l.mu.Unlock()
		return
	}
	l.gracefulStop = true
	l.mu.Unlock()
	l.cancelElection()
}

func (l *leaderLifecycle) onStartedLeading(leaderCtx context.Context) {
	collectionCtx, cancelCollection := context.WithCancel(leaderCtx)
	defer cancelCollection()

	l.mu.Lock()
	// Serialize against a previous callback that is still draining even
	// here: client-go dispatches OnStartedLeading as an unjoined goroutine
	// and can re-enter the election before the previous callback registered
	// itself, so the external drain gate alone cannot see it.
	for l.callbackStarted {
		previousDone := l.callbackDone
		l.mu.Unlock()
		select {
		case <-previousDone:
		case <-leaderCtx.Done():
			// Lost this lease while waiting; nothing was started.
			return
		}
		l.mu.Lock()
	}
	if l.gracefulStop || l.electionCtx.Err() != nil {
		l.mu.Unlock()
		return
	}
	l.callbackStarted = true
	l.callbackDone = make(chan struct{})
	l.cancelCollection = cancelCollection
	if l.shutdownCtx.Err() != nil {
		cancelCollection()
	}
	l.mu.Unlock()

	l.runLoop(collectionCtx)

	// Reset the callback state so a later shutdown cancels the election
	// rather than a stale collection context. If shutdown has begun, stop
	// the election now regardless of whether the lease was also lost while
	// draining: onShutdown has already fired (context.AfterFunc runs once),
	// so nothing else will cancel electionCtx, and leaving it live would
	// keep Start re-entering the election forever and hang the process's
	// shutdown wait group.
	l.mu.Lock()
	l.callbackStarted = false
	done := l.callbackDone
	shutdown := l.shutdownCtx.Err() != nil
	if shutdown {
		l.gracefulStop = true
	}
	l.mu.Unlock()
	close(done)
	if shutdown {
		l.cancelElection()
	}
}

// drainCallback blocks until no collection callback is running, or ctx is
// canceled (returning false). client-go launches OnStartedLeading as an
// unjoined goroutine and LeaderElector.Run returns without waiting for it, so
// without this gate a re-entered election could start a second collection
// loop while the first is still draining, and Start could return before all
// database work has finished.
func (l *leaderLifecycle) drainCallback(ctx context.Context) bool {
	l.mu.Lock()
	if !l.callbackStarted {
		l.mu.Unlock()
		return true
	}
	done := l.callbackDone
	l.mu.Unlock()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

// onStoppedLeading runs as soon as the lease is lost or released, while a batch
// may still be running, so it clears the leader gauge before runLoop returns.
func (l *leaderLifecycle) onStoppedLeading() {
	leader.Set(0)
	if l.isGracefulStop() {
		glog.Info("Run GC: collection loop drained, graceful shutdown complete")
		return
	}
	// Losing the lease never terminates the process: GC is opt-in
	// housekeeping inside the user-facing API server, and the
	// store passes are safe under overlap (SELECT FOR UPDATE plus
	// predicate re-checks). Start re-enters the election.
	glog.Errorf("Run GC: lost leader lease unexpectedly; collection stopped, re-entering election in %v", reelectionBackoff)
}

func (l *leaderLifecycle) isGracefulStop() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.gracefulStop
}

func NewRunGarbageCollector(
	runStore storage.RunStoreInterface,
	clientset kubernetes.Interface,
	namespace string,
	indexReady func() bool,
	indexPrepare func(context.Context) (bool, error),
) *RunGarbageCollector {
	return &RunGarbageCollector{
		runStore:     runStore,
		clientset:    clientset,
		namespace:    namespace,
		nowFunc:      func() int64 { return time.Now().Unix() },
		indexReady:   indexReady,
		indexPrepare: indexPrepare,
	}
}

// Start launches the GC loop. It blocks until ctx is canceled and runLoop has
// finished draining its current batch while the leader lease is still renewed.
func (gc *RunGarbageCollector) Start(ctx context.Context) {
	archiveRetention := common.GetRunsRetentionTime()
	deleteRetention := common.GetArchivedRunsRetentionTime()
	prepareOnly, err := common.GetRunsGCIndexPrepareOnly()
	if err != nil {
		glog.Errorf("Run GC disabled: %v", err)
		return
	}
	if archiveRetention == 0 && deleteRetention == 0 && !prepareOnly {
		glog.Info("Run GC disabled: both RUNS_RETENTION_TIME and ARCHIVED_RUNS_RETENTION_TIME are empty")
		return
	}
	glog.Infof("Run GC enabled: archive after %v, delete after %v, interval %v, batch %d",
		archiveRetention, deleteRetention, common.GetRunsGCInterval(), common.GetRunsGCBatchSize())

	id := os.Getenv("POD_NAME")
	if id == "" {
		var err error
		id, err = os.Hostname()
		if err != nil {
			glog.Errorf("Run GC: cannot determine pod identity, disabling GC: %v", err)
			return
		}
	}

	lock := &resourcelock.LeaseLock{
		LeaseMeta: metav1.ObjectMeta{
			Name:      leaseName,
			Namespace: gc.namespace,
		},
		Client: gc.clientset.CoordinationV1(),
		LockConfig: resourcelock.ResourceLockConfig{
			Identity: id,
		},
	}

	// Do not stop lease renewal when shutdown begins. The collection callback
	// cancels this context only after its in-flight database operation returns.
	electionCtx, cancelElection := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelElection()

	lifecycle := newLeaderLifecycle(ctx, electionCtx, cancelElection, gc.runLoop)
	stopShutdownHook := context.AfterFunc(ctx, lifecycle.onShutdown)
	defer stopShutdownHook()

	electionConfig := leaderelection.LeaderElectionConfig{
		Lock:            lock,
		LeaseDuration:   15 * time.Second,
		RenewDeadline:   10 * time.Second,
		RetryPeriod:     2 * time.Second,
		ReleaseOnCancel: false,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(leaderContext context.Context) {
				glog.Info("Run GC: acquired leader lease, starting collection loop")
				lifecycle.onStartedLeading(leaderContext)
			},
			OnStoppedLeading: lifecycle.onStoppedLeading,
			OnNewLeader: func(identity string) {
				if identity != id {
					glog.Infof("Run GC: new leader elected: %s", identity)
				}
			},
		},
	}
	if _, electionError := leaderelection.NewLeaderElector(electionConfig); electionError != nil {
		glog.Errorf("Run GC: invalid leader election config, disabling GC: %v", electionError)
		return
	}

	// LeaderElector.Run returns when the lease is lost (acquire -> renew ->
	// return); it never re-enters the election on its own. Loop so a
	// transient renewal failure pauses GC instead of disabling it for the
	// pod's lifetime. A LeaderElector is single-use, so build a fresh one
	// per attempt; the config was validated once above so per-attempt
	// construction cannot fail persistently.
	wait.UntilWithContext(electionCtx, func(loopCtx context.Context) {
		// Never re-enter the election while the previous collection callback
		// is still draining: at most one collection loop may exist.
		if !lifecycle.drainCallback(loopCtx) {
			return
		}
		attemptElector, attemptError := leaderelection.NewLeaderElector(electionConfig)
		if attemptError != nil {
			glog.Errorf("Run GC: failed to recreate leader elector, retrying in %v: %v", reelectionBackoff, attemptError)
			return
		}
		attemptElector.Run(loopCtx)
	}, reelectionBackoff)

	// Stop any not-yet-registered callback from starting (registration
	// re-checks electionCtx under the lifecycle lock), then join the final
	// callback so main's wait group only releases after all in-flight
	// database work has drained.
	cancelElection()
	lifecycle.drainCallback(context.Background())
}

func (gc *RunGarbageCollector) runLoop(ctx context.Context) {
	// Only the lease holder runs this loop, and it returns when the lease is
	// lost or shutdown drains it.
	leader.Set(1)
	defer leader.Set(0)
	state := indexPreparationState{}
	for ctx.Err() == nil {
		delay := gc.runCycle(ctx, &state)
		if !sleepUnlessDone(ctx, delay) {
			return
		}
	}
}

type indexPreparationState struct {
	failures int
	prepared bool
}

// runCycle separates index preparation from retention catch-up. The interval
// starts after a completed build, rather than a ticker firing immediately
// because building took longer than the interval. Every new leader also waits
// once, covering a previous leader that finished building just before losing
// its lease.
func (gc *RunGarbageCollector) runCycle(ctx context.Context, state *indexPreparationState) time.Duration {
	started := time.Now()
	interval := common.GetRunsGCInterval()
	if ctx.Err() != nil {
		return interval
	}
	if gc.indexPrepare != nil {
		prepareOnly, err := common.GetRunsGCIndexPrepareOnly()
		if err != nil {
			glog.Errorf("Run GC disabled: %v", err)
			skippedPasses.WithLabelValues(skipConfigError).Inc()
		}
		// Retention cleared at runtime disables GC; that is not a skip.
		if err != nil || (!prepareOnly && common.GetRunsRetentionTime() == 0 && common.GetArchivedRunsRetentionTime() == 0) {
			*state = indexPreparationState{}
			return interval
		}
		built, err := gc.indexPrepare(ctx)
		if err != nil {
			// An interrupted attempt may have completed one index; require a
			// fresh separation interval after readiness is restored.
			state.prepared = false
			delay := indexRetryDelay(state.failures)
			if state.failures < 4 {
				state.failures++
			}
			if ctx.Err() == nil {
				glog.Warningf("Run GC: index preparation failed; collection paused, retrying in %v: %v", delay, err)
				// The preparer rejects an invalid build timeout before building.
				reason := skipIndexPreparationFailed
				if _, configErr := common.GetRunsGCIndexBuildTimeout(); configErr != nil {
					reason = skipConfigError
				}
				skippedPasses.WithLabelValues(reason).Inc()
			}
			return delay
		}
		state.failures = 0
		// This wait separates a completed build from catch-up; it is not a skip.
		if built || !state.prepared {
			state.prepared = true
			glog.Infof("Run GC: index preparation completed; waiting %v before any retention catch-up", interval)
			return interval
		}
	}
	if indexCheckFailed := gc.collect(ctx); indexCheckFailed {
		// The final catalog check failed independently of preparation.
		state.prepared = false
		return interval
	}
	// Ordinary ticks are measured from the start of the pass. If the drain
	// overran the interval, run the pending tick without another full wait.
	return max(0, interval-time.Since(started))
}

func indexRetryDelay(failures int) time.Duration {
	// Positive jitter avoids synchronized retries, capped at fifteen minutes.
	delay := min(time.Minute<<min(failures, 4), 12*time.Minute)
	return wait.Jitter(delay, 0.25)
}

// sleepUnlessDone pauses between drain batches but returns false immediately
// if ctx is canceled, so shutdown never waits on a drain pause.
func sleepUnlessDone(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// collectionPause reports whether collection must stop. A configuration reload
// can pause a drain between any two batches. The reason is empty when the
// leader context ended, which is not a skip.
func collectionPause(ctx context.Context) (paused bool, reason string) {
	if ctx.Err() != nil {
		return true, ""
	}
	prepareOnly, err := common.GetRunsGCIndexPrepareOnly()
	if err != nil {
		glog.Errorf("Run GC: collection paused: %v", err)
		return true, skipConfigError
	}
	if prepareOnly {
		return true, skipPrepareOnly
	}
	return false, ""
}

func (gc *RunGarbageCollector) collect(ctx context.Context) (indexCheckFailed bool) {
	if paused, reason := collectionPause(ctx); paused {
		recordSkip(reason)
		return false
	}
	// Re-check the index on every tick so applying the index migration takes
	// effect without an API-server restart, and dropping the index stops the
	// unindexed scans instead of silently continuing them.
	if gc.indexReady != nil && !gc.indexReady() {
		glog.Warning("Run GC: skipping collection pass, a required index (idx_run_gc_lifecycle, idx_run_gc_archived) is missing or not usable. " +
			"Background preparation will retry; see docs/agents/development.md for diagnostics.")
		recordSkip(skipIndexUnavailable)
		return true
	}
	started := time.Now()
	outcome := gc.drain(ctx)
	gc.recordPass(outcome, time.Since(started))
	return false
}

type drainOutcome struct {
	// enabled is false when neither pass is configured.
	enabled bool
	// interrupted is true when a pause or cancellation stopped the pass
	// before it finished; pauseReason is empty for cancellation.
	interrupted bool
	pauseReason string
	failed      bool
}

func (gc *RunGarbageCollector) drain(ctx context.Context) drainOutcome {
	now := gc.nowFunc()
	batchSize := common.GetRunsGCBatchSize()
	outcome := drainOutcome{}
	interrupt := func(reason string) drainOutcome {
		outcome.interrupted = true
		outcome.pauseReason = reason
		return outcome
	}

	// Pass 1: drain expired terminal runs into archived state.
	archiveRetention := common.GetRunsRetentionTime()
	if archiveRetention > 0 {
		outcome.enabled = true
		expirationCutoffEpoch := now - int64(archiveRetention/time.Second)
		for {
			if paused, reason := collectionPause(ctx); paused {
				return interrupt(reason)
			}
			archivedRunCount, archiveError := gc.runStore.ArchiveExpiredRuns(expirationCutoffEpoch, batchSize)
			if archiveError != nil {
				glog.Errorf("Run GC archive pass failed: %v", archiveError)
				passErrors.WithLabelValues(passArchive).Inc()
				outcome.failed = true
				break
			}
			if archivedRunCount > 0 {
				runsArchived.Add(float64(archivedRunCount))
				glog.Infof("Run GC: archived %d expired runs (cutoff: %v ago)", archivedRunCount, archiveRetention)
			}
			if archivedRunCount < int64(batchSize) {
				break
			}
			if !sleepUnlessDone(ctx, drainPause) {
				return interrupt("")
			}
		}
	}

	// Pass 2: drain expired archived runs into permanent deletion.
	deleteRetention := common.GetArchivedRunsRetentionTime()
	if deleteRetention > 0 {
		outcome.enabled = true
		expirationCutoffEpoch := now - int64(deleteRetention/time.Second)
		for {
			if paused, reason := collectionPause(ctx); paused {
				return interrupt(reason)
			}
			deletedRunCount, deleteError := gc.runStore.DeleteExpiredArchivedRuns(expirationCutoffEpoch, batchSize)
			if deleteError != nil {
				glog.Errorf("Run GC delete pass failed: %v", deleteError)
				passErrors.WithLabelValues(passDelete).Inc()
				outcome.failed = true
				break
			}
			if deletedRunCount > 0 {
				runsDeleted.Add(float64(deletedRunCount))
				glog.Infof("Run GC: deleted %d expired archived runs (cutoff: %v ago)", deletedRunCount, deleteRetention)
			}
			if deletedRunCount < int64(batchSize) {
				break
			}
			if !sleepUnlessDone(ctx, drainPause) {
				return interrupt("")
			}
		}
	}
	return outcome
}

func recordSkip(reason string) {
	if reason != "" {
		skippedPasses.WithLabelValues(reason).Inc()
	}
}

// recordPass records a finished or interrupted pass. Only a pass that ran to
// completion is timed, and only one without batch errors is a success.
func (gc *RunGarbageCollector) recordPass(outcome drainOutcome, elapsed time.Duration) {
	switch {
	case outcome.interrupted:
		recordSkip(outcome.pauseReason)
	case !outcome.enabled:
		// Retention was cleared at runtime: GC is disabled, not collecting.
	default:
		passDuration.Observe(elapsed.Seconds())
		if !outcome.failed {
			lastSuccess.Set(float64(gc.nowFunc()))
		}
	}
}
