package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// ReconcileAutopilotRuns repairs missed terminal events without dispatching
// work. An invalid cursor starts a pass or marks the end of the current one.
// Advance past unresolved chains so they cannot starve later pages.
func (s *AutopilotService) ReconcileAutopilotRuns(ctx context.Context, after pgtype.UUID, limit int32) (pgtype.UUID, error) {
	if limit <= 0 {
		return pgtype.UUID{}, nil
	}
	if !after.Valid {
		after = pgtype.UUID{Valid: true}
	}
	rows, err := s.Queries.ListRecoverableAutopilotRuns(ctx, db.ListRecoverableAutopilotRunsParams{AfterID: after, RowLimit: limit})
	if err != nil {
		return pgtype.UUID{}, fmt.Errorf("list active automation runs: %w", err)
	}
	var firstErr error
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return pgtype.UUID{}, err
		}
		if err := s.reconcileAutopilotRun(ctx, row); err != nil && !errors.Is(err, pgx.ErrNoRows) && firstErr == nil {
			firstErr = fmt.Errorf("recover automation run %s: %w", row.ID, err)
		}
	}
	if len(rows) == int(limit) {
		return rows[len(rows)-1].ID, firstErr
	}
	return pgtype.UUID{}, firstErr
}

func (s *AutopilotService) reconcileAutopilotRun(ctx context.Context, row db.ListRecoverableAutopilotRunsRow) error {
	if !row.IssueID.Valid {
		task, err := s.Queries.GetAgentTask(ctx, row.TaskID)
		if err != nil {
			return err
		}
		if task.AutopilotRunID == row.ID {
			s.SyncRunFromTask(ctx, task)
		}
		return nil
	}

	run, err := s.Queries.GetAutopilotRunByIssue(ctx, row.IssueID)
	if err != nil {
		return err
	}
	if run.ID != row.ID {
		return nil
	}
	chain, err := s.loadDispatchChain(ctx, run)
	if err != nil {
		return err
	}
	if run.IssueCancellation != nil {
		s.settleRecordedCancellation(ctx, run, chain)
		return nil
	}
	// The root may have failed before a retry or been cancelled by a
	// transfer. Only the final linked attempt decides execution success.
	if last, ok := chain.last(); ok && !chain.active() && (last.Status == "completed" || last.Status == "failed") {
		s.settleRunFromDispatchTask(ctx, run, last)
		return nil
	}
	// Cancellation can settle a run while its dispatch is active. The issue
	// listener also accepts human delivery after a stopped dispatch and
	// rejects early delivery while a retry is still in progress.
	issue, err := s.Queries.GetIssue(ctx, run.IssueID)
	if err != nil {
		return err
	}
	s.SyncRunFromIssue(ctx, issue)
	return nil
}
