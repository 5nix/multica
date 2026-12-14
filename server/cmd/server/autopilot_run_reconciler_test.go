package main

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/service"
	dbfx "github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestAutopilotRecoveryAtStartup(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	f := dispatchCreateIssueAutopilot(t, "Missed completion")
	runTaskWithBudget(t, f.queries, f.taskID, 1)
	// The queue committed, but no run listener received the event.
	offline := service.NewTaskService(f.queries, testPool, nil, events.New())
	if _, err := offline.CompleteTask(ctx, f.taskID, []byte(`{"output":"finished"}`), "", "", "", false, "", ""); err != nil {
		t.Fatal(err)
	}
	requireRunStatus(t, f, "issue_created")

	bus := events.New()
	svc := service.NewAutopilotService(f.queries, testPool, bus, service.NewTaskService(f.queries, testPool, nil, bus))
	registerAutopilotListeners(bus, svc)
	runID := util.UUIDToString(f.run.ID)
	var published int
	bus.Subscribe(protocol.EventAutopilotRunDone, func(e events.Event) {
		if e.Payload.(map[string]any)["run_id"] == runID {
			published++
			cancel()
		}
	})
	runAutopilotRunReconciler(ctx, svc)
	requireRunStatus(t, f, "completed")
	bus.Publish(events.Event{Type: protocol.EventTaskCompleted, Payload: map[string]any{"task_id": util.UUIDToString(f.taskID)}})
	if published != 1 {
		t.Fatalf("got %d outcomes after late delivery", published)
	}
	if tasks, err := f.queries.ListTasksByIssue(t.Context(), f.run.IssueID); err != nil || len(tasks) != 1 || tasks[0].ID != f.taskID {
		t.Fatal("recovery changed dispatch")
	}
}

func TestAutopilotRecoveryPassesStoppedDispatch(t *testing.T) {
	ctx := t.Context()
	first := dispatchCreateIssueAutopilot(t, "Stopped dispatch")
	last := dispatchCreateIssueAutopilot(t, "Completed dispatch")
	if first.run.ID.String() > last.run.ID.String() {
		first, last = last, first
	}
	if _, err := first.queries.CancelAgentTask(ctx, first.taskID); err != nil {
		t.Fatal(err)
	}
	runTaskWithBudget(t, last.queries, last.taskID, 1)
	offline := service.NewTaskService(last.queries, testPool, nil, events.New())
	if _, err := offline.CompleteTask(ctx, last.taskID, []byte(`{"output":"finished"}`), "", "", "", false, "", ""); err != nil {
		t.Fatal(err)
	}

	// A cancelled task waits for issue delivery and remains eligible for
	// future passes. It must not monopolize a one-row batch.
	pass := func() {
		t.Helper()
		var after pgtype.UUID
		for {
			next, err := first.autopilotSvc.ReconcileAutopilotRuns(ctx, after, 1)
			if err != nil {
				t.Fatal(err)
			}
			if !next.Valid {
				break
			}
			if after.Valid && next.String() <= after.String() {
				t.Fatal("cursor failed to advance")
			}
			after = next
		}
	}
	pass()
	requireRunStatus(t, first, "issue_created")
	requireRunStatus(t, last, "completed")
	if _, err := testPool.Exec(ctx, "UPDATE issue SET status='in_review' WHERE id=$1", first.run.IssueID); err != nil {
		t.Fatal(err)
	}
	pass()
	requireRunStatus(t, first, "completed")
}

func TestAutopilotRecoveryWithoutDispatchLink(t *testing.T) {
	ctx := t.Context()
	fixture := dbfx.New(testPool, testWorkspaceID, testUserID)
	pending := dispatchCreateIssueAutopilot(t, "Human delivery")
	legacy := dispatchCreateIssueAutopilot(t, "Unlinked dispatch")
	fixture.Exec(t, "UPDATE autopilot_run SET task_id=NULL WHERE id IN ($1,$2)", pending.run.ID, legacy.run.ID)
	fixture.Exec(t, "DELETE FROM agent_task_queue WHERE id=$1", pending.taskID)
	fixture.Exec(t, "UPDATE issue SET status='todo', assignee_type='member',assignee_id=$2 WHERE id=$1", pending.run.IssueID, parseUUID(testUserID))
	runTaskWithBudget(t, legacy.queries, legacy.taskID, 1)
	offline := service.NewTaskService(legacy.queries, testPool, nil, events.New())
	if _, err := offline.FailTask(ctx, legacy.taskID, "dispatch failed", "", "", "", "agent_error", false, "", ""); err != nil {
		t.Fatal(err)
	}

	params := db.ListRecoverableAutopilotRunsParams{AfterID: pgtype.UUID{Valid: true}, RowLimit: 100}
	for {
		rows, err := pending.queries.ListRecoverableAutopilotRuns(ctx, params)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			if row.ID == pending.run.ID {
				t.Error("ordinary pending work scheduled for recovery")
			}
		}
		if len(rows) < int(params.RowLimit) {
			break
		}
		params.AfterID = rows[len(rows)-1].ID
	}
	fixture.Exec(t, "UPDATE issue SET status='in_review' WHERE id=$1", pending.run.IssueID)
	var cursor pgtype.UUID
	var err error
	for {
		cursor, err = pending.autopilotSvc.ReconcileAutopilotRuns(ctx, cursor, 100)
		if err != nil {
			t.Fatal(err)
		}
		if !cursor.Valid {
			break
		}
	}
	requireRunStatus(t, pending, "completed")
	if run := requireRunStatus(t, legacy, "failed"); run.TaskID != legacy.taskID {
		t.Fatal("lost the original dispatch")
	}
}

func TestAutopilotRecoveryIssueCancellation(t *testing.T) {
	ctx := t.Context()
	const custom = "withdrawn_by_owner"
	fx := dbfx.New(testPool, testWorkspaceID, testUserID)
	fx.Exec(t, `INSERT INTO issue_status (workspace_id, key, name, description, category, color, is_system, position)
		VALUES ($1, $2, 'Withdrawn by owner', '', 'closed', '#717171', false, 1)`, testWorkspaceID, custom)
	t.Cleanup(func() {
		fx.Exec(t, "DELETE FROM issue_status WHERE workspace_id=$1 AND key=$2", testWorkspaceID, custom)
	})
	for _, status := range []string{"cancelled", custom} {
		t.Run(status, func(t *testing.T) {
			f := dispatchCreateIssueAutopilot(t, "Missed issue cancellation")
			runTaskWithBudget(t, f.queries, f.taskID, 1)
			fx.Exec(t, "UPDATE issue SET status=$2 WHERE id=$1", f.run.IssueID, status)
			requireRunStatus(t, f, "issue_created")
			var after pgtype.UUID
			for {
				next, err := f.autopilotSvc.ReconcileAutopilotRuns(ctx, after, 100)
				if err != nil {
					t.Fatal(err)
				}
				if !next.Valid {
					break
				}
				after = next
			}
			requireRunStatus(t, f, "failed")
			if _, err := f.taskSvc.CompleteTask(ctx, f.taskID, []byte(`{"output":"late"}`), "", "", "", false, "", ""); err != nil {
				t.Fatal(err)
			}
			if got := requireRunStatus(t, f, "failed"); got.FailureReason.String != "issue "+status {
				t.Fatalf("lost cancellation reason: %+v", got.FailureReason)
			}
		})
	}
}
