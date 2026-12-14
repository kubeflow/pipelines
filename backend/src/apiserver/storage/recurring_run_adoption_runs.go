// Copyright 2026 The Kubeflow Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy at http://www.apache.org/licenses/LICENSE-2.0

package storage

import (
	"context"
	"database/sql/driver"
	"fmt"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/golang/glog"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
)

func recurringRunAdoptionQuery(q dialect.QuoteFunction, jobID string) sq.SelectBuilder {
	run := dialect.QualifiedColumn(q, "run_details")
	ref := dialect.QualifiedColumn(q, "resource_references")
	candidate := dialect.QualifiedColumn(q, "candidates")
	query := sq.Select().FromSelect(recurringRunAssociation(q, jobID), q("candidates")).
		Join(q("run_details") + " ON " + run("UUID") + " = " + candidate("UUID"))
	for _, column := range []string{"UUID", "DisplayName", "Name", "ImportedFrom", "CreatedAtInSec", "ScheduledAtInSec"} {
		query = query.Column(run(column))
	}
	for _, column := range []string{"State", "Conditions", "WorkflowSpecManifest", "WorkflowRuntimeManifest", "StateHistory"} {
		query = query.Column("COALESCE(" + run(column) + ", '')")
	}
	// Match GetRun: native fields take precedence over legacy references. The
	// (ResourceUUID, ResourceType, ReferenceType) primary key bounds each fallback.
	for _, field := range []struct {
		column    string
		reference model.ResourceType
	}{
		{"Namespace", model.NamespaceResourceType}, {"PipelineVersionId", model.PipelineVersionResourceType},
	} {
		fallback := sq.Select(ref("ReferenceUUID")).From(q("resource_references")).
			Where(sq.Expr(ref("ResourceUUID") + " = " + run("UUID"))).
			Where(sq.Eq{ref("ResourceType"): model.RunResourceType, ref("ReferenceType"): field.reference})
		query = query.Column(sq.Expr("COALESCE(NULLIF("+run(field.column)+", ''), (?), '')", fallback))
	}
	return query.OrderBy(run("UUID"))
}

// VisitRunsForRecurringRunAdoption streams scheduling evidence in one cancellable
// query. It deliberately includes records whose runtime manifest has not yet been
// reported: unlike GetRun's API response, their persisted spec is valid evidence.
// Metrics, tasks and unrelated pipeline payloads are not needed by the planner.
// The visitor can discard each manifest after extracting its scheduling evidence;
// the store does not retain a full history of manifests in memory.
func (s *RunStore) VisitRunsForRecurringRunAdoption(ctx context.Context, jobID string, visit func(*model.Run) error) error {
	return s.visitRunsForRecurringRunAdoption(ctx, jobID, visit, 30*time.Second)
}

func (s *RunStore) visitRunsForRecurringRunAdoption(ctx context.Context, jobID string, visit func(*model.Run) error, idleTimeout time.Duration) error {
	// Bound a stalled query or row without limiting the total duration of a
	// progressing inventory. QueryContext propagates cancellation to the driver.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	idle := time.AfterFunc(idleTimeout, cancel)
	defer idle.Stop()
	fail := func(err error) error {
		return util.NewInternalServerError(err, "Failed to inventory runs for recurring run %s; retry adoption after restoring database access", jobID)
	}
	query, args, err := s.dbDialect.FinalizeSelect(recurringRunAdoptionQuery(s.dbDialect.QuoteIdentifier, jobID))
	if err != nil {
		return fail(err)
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fail(err)
	}
	defer conn.Close()
	// A driver disconnect can leave MySQL executing the SELECT. Pin the
	// session so the ID belongs to this query.
	if s.dbDialect.Name() == "mysql" {
		var id uint64
		if err := conn.QueryRowContext(ctx, "SELECT CONNECTION_ID()").Scan(&id); err != nil {
			return fail(err)
		}
		defer func() {
			if ctx.Err() == nil {
				return
			}
			// Discard the session before requesting a control connection.
			// Returning it for reuse could interrupt an unrelated request,
			// and keeping it pinned can exhaust the pool during cancellation.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			control, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			if _, err := s.db.ExecContext(control, fmt.Sprintf("KILL QUERY %d", id)); err != nil {
				glog.Warningf("Failed to cancel recurring run adoption query on MySQL session %d: %v", id, err)
			}
		}()
	}
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return fail(err)
	}
	defer rows.Close()
	for rows.Next() {
		idle.Reset(idleTimeout)
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		run := &model.Run{RecurringRunId: jobID}
		if err := rows.Scan(&run.UUID, &run.DisplayName, &run.K8SName, &run.ImportedFrom,
			&run.CreatedAtInSec, &run.ScheduledAtInSec, &run.State, &run.Conditions,
			&run.WorkflowSpecManifest, &run.WorkflowRuntimeManifest, &run.StateHistoryString, &run.Namespace, &run.PipelineVersionId); err != nil {
			return fail(fmt.Errorf("read adoption inventory: %w", err))
		}
		if err := visit(run); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return fail(err)
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	return nil
}

// ListRunsForRecurringRunAdoption collects the inventory for callers that need a
// slice. Online adoption uses VisitRunsForRecurringRunAdoption to release manifest
// payloads as each row is processed.
func (s *RunStore) ListRunsForRecurringRunAdoption(ctx context.Context, jobID string) ([]*model.Run, error) {
	var runs []*model.Run
	err := s.VisitRunsForRecurringRunAdoption(ctx, jobID, func(run *model.Run) error {
		runs = append(runs, run)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return runs, nil
}
