package service

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/entitlement"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestReconcileAutopilotRunsRunOnlyQuota(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		task, run, state string
		used             int64
	}{
		{"completed", "completed", "consumed", 1},
		{"failed", "failed", "released", 0},
		{"cancelled", "failed", "released", 0},
	} {
		t.Run(tc.task, func(t *testing.T) {
			f := newAutopilotQuotaFixture(t, entitlement.ActionEnforce, 1)
			f.service.TaskSvc = &TaskService{Queries: f.queries, TxStarter: f.pool, Bus: f.service.Bus}
			ap, err := f.queries.GetAutopilot(ctx, f.autopilotID)
			if err != nil {
				t.Fatal(err)
			}
			run, _, err := f.service.createAutopilotRunWithQuota(ctx, f.workspaceID, "api", "missed-event", f.createRunArgs)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.service.dispatchRunOnly(ctx, ap, &run, f.publisherID); err != nil {
				t.Fatal(err)
			}
			if _, err := f.pool.Exec(ctx, `UPDATE agent_task_queue SET status = 'running', started_at = now() WHERE id = $1`, run.TaskID); err != nil {
				t.Fatal(err)
			}

			scan := func() {
				t.Helper()
				var after pgtype.UUID
				for {
					next, err := f.service.ReconcileAutopilotRuns(ctx, after, 100)
					if err != nil {
						t.Fatal(err)
					}
					if !next.Valid {
						return
					}
					if next == after {
						t.Fatal("recovery cursor did not advance")
					}
					after = next
				}
			}
			check := func(status, state string, used, reserved int64) pgtype.Timestamptz {
				t.Helper()
				got, err := f.queries.GetAutopilotRun(ctx, run.ID)
				if err != nil || got.Status != status || got.TaskID != run.TaskID || got.QuotaReservationID != run.QuotaReservationID {
					t.Fatalf("run = %+v, %v; want %s with original task and reservation", got, err, status)
				}
				if status == "failed" && tc.task == "cancelled" && got.ReasonCode.String != "member_cancelled" {
					t.Fatalf("cancellation reason = %v, want member_cancelled", got.ReasonCode)
				}
				var actual string
				var finalized pgtype.Timestamptz
				var u, r int64
				err = f.pool.QueryRow(ctx, `
					SELECT q.state, q.finalized_at, p.used_count, p.reserved_count
					FROM autopilot_quota_reservation q
					JOIN autopilot_quota_period p USING (workspace_id, period_start, period_end)
					WHERE q.workspace_id = $1 AND q.id = $2`, f.workspaceID, run.QuotaReservationID).Scan(&actual, &finalized, &u, &r)
				if err != nil || actual != state || finalized.Valid != (reserved == 0) || u != used || r != reserved {
					t.Fatalf("quota = %s finalized=%v used=%d reserved=%d, %v; want %s used=%d reserved=%d", actual, finalized, u, r, err, state, used, reserved)
				}
				return finalized
			}
			scan()
			check("running", "reserved", 0, 1)

			// Persist the task outcome without publishing its terminal event.
			switch tc.task {
			case "completed":
				_, err = f.queries.CompleteAgentTask(ctx, db.CompleteAgentTaskParams{ID: run.TaskID, Result: []byte(`{"summary":"done"}`)})
			case "failed":
				_, err = f.queries.FailAgentTask(ctx, db.FailAgentTaskParams{ID: run.TaskID, Error: pgtype.Text{String: "task failed", Valid: true}})
			case "cancelled":
				_, err = f.queries.CancelAgentTaskByUser(ctx, db.CancelAgentTaskByUserParams{
					ID: run.TaskID, CancelledByType: pgtype.Text{String: "member", Valid: true}, CancelledByID: f.publisherID,
				})
			}
			if err != nil {
				t.Fatal(err)
			}
			check("running", "reserved", 0, 1)
			scan()
			first := check(tc.run, tc.state, tc.used, 0)
			scan()
			if again := check(tc.run, tc.state, tc.used, 0); !again.Time.Equal(first.Time) {
				t.Fatal("repeat scan changed reservation finalization time")
			}
		})
	}
}
