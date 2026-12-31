// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0

package storage

import (
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
)

const concurrentDeliveries = 8

type concurrentWriteResult struct {
	payload  string
	artifact *model.Artifact
	link     *model.ArtifactTask
	err      error
}

// deliverConcurrently sends one write per pool at the same time; payloadFor picks each write's artifact name.
func deliverConcurrently(f productionWriteFixture, operationID string, payloadFor func(int) string) []concurrentWriteResult {
	start := make(chan struct{})
	results := make([]concurrentWriteResult, concurrentDeliveries)
	var wg sync.WaitGroup
	for i := range concurrentDeliveries {
		wg.Add(1)
		go func() {
			defer wg.Done()
			payload := payloadFor(i)
			<-start
			artifact, link, err := f.store(i).CreateArtifactWithTask(f.artifact(payload), f.link("model"), operationID)
			results[i] = concurrentWriteResult{payload: payload, artifact: artifact, link: link, err: err}
		}()
	}
	close(start)
	wg.Wait()
	return results
}

func TestCreateArtifactWithTask_ConcurrentSameIdentityProductionDatabases(t *testing.T) {
	for _, driver := range []string{"mysql", "pgx"} {
		t.Run(driver, func(t *testing.T) {
			dbs, d := recurringIntegrationDatabases(t, driver)
			f := newProductionWriteFixture(t, dbs, d, "concurrent-identity-run")

			results := deliverConcurrently(f, "operation-concurrent", func(int) string { return "model" })

			for i, r := range results {
				require.NoError(t, r.err, "delivery %d", i)
				require.Equal(t, results[0].artifact.UUID, r.artifact.UUID, "delivery %d returned a different artifact", i)
				require.Equal(t, results[0].link.UUID, r.link.UUID, "delivery %d returned a different link", i)
			}
			artifacts, links, identities := countRetryCleanupRows(t, dbs[0])
			require.Equal(t, []int{1, 1, 1}, []int{artifacts, links, identities})
		})
	}
}

func TestCreateArtifactWithTask_ConcurrentChangedPayloadProductionDatabases(t *testing.T) {
	for _, driver := range []string{"mysql", "pgx"} {
		t.Run(driver, func(t *testing.T) {
			dbs, d := recurringIntegrationDatabases(t, driver)
			f := newProductionWriteFixture(t, dbs, d, "concurrent-conflict-run")

			results := deliverConcurrently(f, "operation-conflict", func(i int) string {
				if i%2 == 0 {
					return "model"
				}
				return "different-model"
			})

			var winner *concurrentWriteResult
			for i := range results {
				if results[i].err == nil {
					winner = &results[i]
					break
				}
			}
			require.NotNil(t, winner, "one payload must win the operation identity")
			for i, r := range results {
				if r.payload == winner.payload {
					require.NoError(t, r.err, "delivery %d carries the winning payload", i)
					require.Equal(t, winner.artifact.UUID, r.artifact.UUID, "delivery %d returned a different artifact", i)
					continue
				}
				require.Equal(t, codes.InvalidArgument, statusCode(r.err), "delivery %d: %v", i, r.err)
			}
			artifacts, links, identities := countRetryCleanupRows(t, dbs[0])
			require.Equal(t, []int{1, 1, 1}, []int{artifacts, links, identities})
		})
	}
}

func TestCreateArtifactsWithTasks_PayloadConflictRollsBackBatchProductionDatabases(t *testing.T) {
	for _, driver := range []string{"mysql", "pgx"} {
		t.Run(driver, func(t *testing.T) {
			dbs, d := recurringIntegrationDatabases(t, driver)
			f := newProductionWriteFixture(t, dbs, d, "batch-rollback-run")

			_, _, err := f.write(0, "operation-1")
			require.NoError(t, err)

			_, _, err = f.store(1).CreateArtifactsWithTasks(
				[]*model.Artifact{f.artifact("fresh"), f.artifact("different-model")},
				[]*model.ArtifactTask{f.link("fresh"), f.link("model")},
				[]string{"operation-fresh", "operation-1"},
			)
			require.Equal(t, codes.InvalidArgument, statusCode(err), "unexpected error: %v", err)
			artifacts, links, identities := countRetryCleanupRows(t, dbs[0])
			require.Equal(t, []int{1, 1, 1}, []int{artifacts, links, identities}, "the conflicting batch must not commit its fresh item")

			created, _, err := f.store(2).CreateArtifactsWithTasks(
				[]*model.Artifact{f.artifact("fresh")},
				[]*model.ArtifactTask{f.link("fresh")},
				[]string{"operation-fresh"},
			)
			require.NoError(t, err)
			require.Len(t, created, 1)
			artifacts, links, identities = countRetryCleanupRows(t, dbs[0])
			require.Equal(t, []int{2, 2, 2}, []int{artifacts, links, identities})
		})
	}
}

// A legacy batch and an operation-ID batch that touch the same two runs in
// opposite order must both commit: every multi-run batch takes its run locks
// in sorted order before inserting.
func TestCreateArtifactsWithTasks_MixedClientsOppositeRunOrderProductionDatabases(t *testing.T) {
	const rounds = 20
	for _, driver := range []string{"mysql", "pgx"} {
		t.Run(driver, func(t *testing.T) {
			dbs, d := recurringIntegrationDatabases(t, driver)
			runA := newProductionWriteFixture(t, dbs, d, "lock-order-run-a")
			runB := newProductionWriteFixture(t, dbs, d, "lock-order-run-b")

			for round := range rounds {
				legacy := fmt.Sprintf("legacy-%d", round)
				replayable := fmt.Sprintf("replayable-%d", round)
				start := make(chan struct{})
				errs := make([]error, 2)
				var wg sync.WaitGroup
				wg.Add(2)
				go func() {
					defer wg.Done()
					<-start
					_, _, errs[0] = runA.store(0).CreateArtifactsWithTasks(
						[]*model.Artifact{runB.artifact(legacy), runA.artifact(legacy)},
						[]*model.ArtifactTask{runB.link(legacy), runA.link(legacy)},
						[]string{"", ""},
					)
				}()
				go func() {
					defer wg.Done()
					<-start
					_, _, errs[1] = runA.store(1).CreateArtifactsWithTasks(
						[]*model.Artifact{runA.artifact(replayable), runB.artifact(replayable)},
						[]*model.ArtifactTask{runA.link(replayable), runB.link(replayable)},
						[]string{"operation-a-" + replayable, "operation-b-" + replayable},
					)
				}()
				close(start)
				wg.Wait()
				require.NoError(t, errs[0], "round %d: legacy batch", round)
				require.NoError(t, errs[1], "round %d: operation-ID batch", round)
			}
			artifacts, links, identities := countRetryCleanupRows(t, dbs[0])
			require.Equal(t, []int{4 * rounds, 4 * rounds, 2 * rounds}, []int{artifacts, links, identities})
		})
	}
}

// CreateArtifactTasks links existing artifacts to several runs in one
// transaction. It must take its run locks in the same sorted order as an
// operation-ID artifact batch, or the two deadlock on opposite run orders.
func TestCreateArtifactTasks_OppositeRunOrderToOperationIDBatchProductionDatabases(t *testing.T) {
	const rounds = 20
	for _, driver := range []string{"mysql", "pgx"} {
		t.Run(driver, func(t *testing.T) {
			dbs, d := recurringIntegrationDatabases(t, driver)
			runA := newProductionWriteFixture(t, dbs, d, "link-order-run-a")
			runB := newProductionWriteFixture(t, dbs, d, "link-order-run-b")
			artifactA, _, err := runA.store(2).CreateArtifactWithTask(runA.artifact("seed"), runA.link("seed"), "")
			require.NoError(t, err)
			artifactB, _, err := runB.store(2).CreateArtifactWithTask(runB.artifact("seed"), runB.link("seed"), "")
			require.NoError(t, err)
			input := func(f productionWriteFixture, artifact *model.Artifact, key string) *model.ArtifactTask {
				link := f.link(key)
				link.ArtifactID = artifact.UUID
				link.Type = model.IOType(apiv2.IOType_COMPONENT_INPUT)
				return link
			}

			for round := range rounds {
				key := fmt.Sprintf("round-%d", round)
				start := make(chan struct{})
				errs := make([]error, 2)
				var wg sync.WaitGroup
				wg.Add(2)
				go func() {
					defer wg.Done()
					<-start
					_, errs[0] = NewArtifactTaskStore(dbs[0], util.NewUUIDGenerator(), d).CreateArtifactTasks(
						[]*model.ArtifactTask{input(runB, artifactB, key), input(runA, artifactA, key)},
					)
				}()
				go func() {
					defer wg.Done()
					<-start
					_, _, errs[1] = runA.store(1).CreateArtifactsWithTasks(
						[]*model.Artifact{runA.artifact(key), runB.artifact(key)},
						[]*model.ArtifactTask{runA.link(key), runB.link(key)},
						[]string{"operation-a-" + key, "operation-b-" + key},
					)
				}()
				close(start)
				wg.Wait()
				require.NoError(t, errs[0], "round %d: link batch", round)
				require.NoError(t, errs[1], "round %d: operation-ID batch", round)
			}
			artifacts, links, identities := countRetryCleanupRows(t, dbs[0])
			require.Equal(t, []int{2 + 2*rounds, 2 + 4*rounds, 2 * rounds}, []int{artifacts, links, identities})
		})
	}
}

// pauseArtifactReadDialect blocks the first read of an artifact row until
// resume is closed. The replay builds that query after it has locked the run,
// so the test can run another write while the replay holds the run lock.
type pauseArtifactReadDialect struct {
	dialect.DBDialect
	paused chan struct{}
	resume chan struct{}
	once   *sync.Once
}

func (d pauseArtifactReadDialect) pause(query string) {
	if strings.Contains(query, "FROM "+d.QuoteIdentifier(artifactTableName)+" ") {
		d.once.Do(func() {
			close(d.paused)
			<-d.resume
		})
	}
}

func (d pauseArtifactReadDialect) SelectForUpdate(query string) string {
	d.pause(query)
	return d.DBDialect.SelectForUpdate(query)
}

func (d pauseArtifactReadDialect) SelectForShare(query string) string {
	d.pause(query)
	return d.DBDialect.SelectForShare(query)
}

// waitForLockWait waits until some transaction on the test database is blocked
// on a row lock. It fails if the waiting call returns first.
func waitForLockWait(t *testing.T, db *sql.DB, driver string, done <-chan struct{}, callErr *error) {
	t.Helper()
	pollInterval := 10 * time.Millisecond
	query := "SELECT COUNT(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND datname = current_database()"
	if driver == "mysql" {
		// A foreign-key check that waits shows up here but not in innodb_trx.
		query = "SELECT COUNT(*) FROM performance_schema.data_lock_waits"
		var version string
		require.NoError(t, db.QueryRow("SELECT VERSION()").Scan(&version))
		if strings.Contains(version, "MariaDB") {
			query = "SELECT COUNT(*) FROM information_schema.INNODB_LOCK_WAITS"
			// Allow MariaDB to refresh its InnoDB lock snapshot between polls.
			pollInterval = 200 * time.Millisecond
		}
	}
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(pollInterval) {
		select {
		case <-done:
			require.FailNow(t, "the input-link insert returned before it waited on a lock", "error: %v", *callErr)
		default:
		}
		var waiting int
		require.NoError(t, db.QueryRow(query).Scan(&waiting))
		if waiting > 0 {
			return
		}
	}
	require.FailNow(t, "the input-link insert never waited on a lock")
}

// A replay locks the run and then reads the artifact it returns. A concurrent
// input link to that artifact for another task of the same run takes a
// foreign-key lock on the artifact and then waits for the run. The replay's
// artifact read must not wait on that foreign-key lock, or the two deadlock.
func TestCreateArtifactWithTask_ReplayWhileInputLinkWaitsOnRunProductionDatabases(t *testing.T) {
	for _, driver := range []string{"mysql", "pgx"} {
		t.Run(driver, func(t *testing.T) {
			dbs, d := recurringIntegrationDatabases(t, driver)
			f := newProductionWriteFixture(t, dbs, d, "replay-input-link-run")
			original, _, err := f.write(0, "producer-operation")
			require.NoError(t, err)
			downstream, err := NewTaskStore(dbs[0], util.NewFakeTimeForEpoch(), util.NewUUIDGenerator(), d).CreateTask(&model.Task{
				Namespace:   "retry-ns",
				RunUUID:     f.runID,
				Name:        "consumer",
				Fingerprint: f.runID + "-consumer",
				ScopePath:   "root.consumer",
				Type:        model.TaskType(apiv2.PipelineTask_RUNTIME),
				State:       model.TaskStatus(apiv2.PipelineTask_RUNNING),
				Pods:        model.JSONSlice{},
				TypeAttrs:   model.JSONData{},
			})
			require.NoError(t, err)

			pausing := pauseArtifactReadDialect{
				DBDialect: d,
				paused:    make(chan struct{}),
				resume:    make(chan struct{}),
				once:      &sync.Once{},
			}
			var resumeOnce sync.Once
			resume := func() { resumeOnce.Do(func() { close(pausing.resume) }) }
			// A failed assertion must not leave the replay holding its locks.
			t.Cleanup(resume)
			replayDone := make(chan struct{})
			var replayed *model.Artifact
			var replayErr error
			go func() {
				defer close(replayDone)
				replayed, _, replayErr = NewArtifactStore(dbs[0], util.NewFakeTimeForEpoch(), util.NewUUIDGenerator(), pausing).
					CreateArtifactWithTask(f.artifact("model"), f.link("model"), "producer-operation")
			}()
			<-pausing.paused

			linkDone := make(chan struct{})
			var linkErr error
			go func() {
				defer close(linkDone)
				_, linkErr = NewArtifactTaskStore(dbs[1], util.NewUUIDGenerator(), d).CreateArtifactTasks([]*model.ArtifactTask{{
					ArtifactID:  original.UUID,
					TaskID:      downstream.UUID,
					RunUUID:     f.runID,
					Type:        model.IOType(apiv2.IOType_COMPONENT_INPUT),
					ArtifactKey: "model",
					Producer:    model.JSONData{"taskName": "producer"},
				}})
			}()
			waitForLockWait(t, dbs[2], driver, linkDone, &linkErr)
			resume()
			<-replayDone
			<-linkDone

			require.NoError(t, replayErr, "replay")
			require.NoError(t, linkErr, "input link")
			require.Equal(t, original.UUID, replayed.UUID)
			var inputLinks int
			require.NoError(t, dbs[0].QueryRow(
				"SELECT COUNT(*) FROM "+d.QuoteIdentifier(artifactTaskTableName)+" WHERE "+d.QuoteIdentifier("TaskID")+" = "+placeholder(driver),
				downstream.UUID,
			).Scan(&inputLinks))
			require.Equal(t, 1, inputLinks)
		})
	}
}

func placeholder(driver string) string {
	if driver == "pgx" {
		return "$1"
	}
	return "?"
}
