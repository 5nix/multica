package handler

import (
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// A healthy preflight is not a reservation. A different instance can commit a
// limit before the daemon obtains the task lock, including for legacy starts.
func TestTeamQuotaLaunchFence(t *testing.T) {
	for _, tc := range []struct {
		name           string
		legacy, native bool
	}{
		{"shared_claim", false, false},
		{"shared_legacy", true, false},
		{"native_claim", false, true},
		{"native_legacy", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSharedQuota(t)
			ctx, svc := t.Context(), testHandler.TaskService
			if tc.native {
				useSharedQuota(nil)
				dbfx.Cleanup(t, "DELETE FROM runtime_rate_limit WHERE runtime_id=$1", f.primary.RuntimeID)
			} else {
				useSharedQuota(f.registry(t))
			}
			task := f.assign(t, f.primary)
			f.deliver(t, task, f.primary, false)
			row, err := testHandler.Queries.GetAgentTask(ctx, parseUUID(task.id))
			if err != nil {
				t.Fatal(err)
			}
			claim := db.LockAgentTaskStartClaimParams{ID: row.ID, RuntimeID: row.RuntimeID, DispatchedAt: row.DispatchedAt}
			if settled, err := svc.SettleUnavailableFallback(ctx, row); err != nil || settled {
				t.Fatalf("healthy preflight: settled=%v err=%v", settled, err)
			}
			observe := func(age time.Duration, used int) {
				t.Helper()
				if !tc.native {
					f.put(t, 204, f.report(age, float64(used)))
					useSharedQuota(f.registry(t))
					return
				}
				at := f.now.Add(-age)
				snapshot := map[string]any{"source": "native", "observed_at": at, "windows": []map[string]any{{"kind": "weekly", "used_percent": used}}}
				dbfx.Exec(t, `INSERT INTO runtime_rate_limit(runtime_id, workspace_id, snapshot, observed_at)
					VALUES ($1,$2,$3,$4) ON CONFLICT(runtime_id) DO UPDATE SET
					snapshot=EXCLUDED.snapshot, observed_at=EXCLUDED.observed_at, updated_at=now()`, row.RuntimeID, testWorkspaceID, snapshot, at)
			}
			start := func() (*db.AgentTaskQueue, error) {
				if tc.legacy {
					return svc.StartTask(ctx, row.ID)
				}
				return svc.StartTaskForClaim(ctx, claim)
			}
			observe(3*time.Minute, 100)
			if _, err := start(); !errors.Is(err, pgx.ErrNoRows) {
				t.Fatalf("exhausted subscription started after healthy preflight: %v", err)
			}
			unchanged, err := testHandler.Queries.GetAgentTask(ctx, row.ID)
			if err != nil || unchanged.Status != "dispatched" || unchanged.StartedAt.Valid || !unchanged.DispatchedAt.Time.Equal(row.DispatchedAt.Time) {
				t.Fatalf("refusal did not preserve the unstarted generation: %v", err)
			}
			observe(2*time.Minute, 25)
			running, err := start()
			if err != nil || running.Status != "running" {
				t.Fatalf("start after recovery: %v", err)
			}
			observe(time.Minute, 100)
			replay, err := svc.StartTaskForClaim(ctx, claim)
			if err != nil || replay.Status != "running" || !replay.StartedAt.Time.Equal(running.StartedAt.Time) {
				t.Fatalf("running generation changed on replay: %v", err)
			}
			if n := taskCountFor(t, task.issue, f.agent); n != 1 {
				t.Fatalf("unexpected task count: %d", n)
			}
		})
	}
}

// A failed observation cannot keep a withdrawn grant in the issue's queue.
func TestTeamQuotaRefreshRevokedWithInvalidProbe(t *testing.T) {
	f := newSharedQuota(t)
	useSharedQuota(f.registry(t))
	owner, _ := createEphemeralMember(t, testWorkspaceID, "runtime-owner", "member")
	dbfx.Exec(t, "UPDATE agent_runtime SET owner_id=$2, visibility='private', shared_with=ARRAY[$3::uuid] WHERE id=$1", f.primary.RuntimeID, owner, testUserID)
	f.put(t, 204, f.report(time.Minute, 10))
	task := f.assign(t, f.primary)
	dbfx.Exec(t, `UPDATE team_quota_probe SET samples='[{}]' WHERE runtime_id=$1`, f.primary.RuntimeID)
	dbfx.Exec(t, "UPDATE agent_runtime SET shared_with='{}' WHERE id=$1", f.primary.RuntimeID)
	testHandler.TaskService.RefreshTeamFallback(t.Context(), []pgtype.UUID{f.binding.RuntimeID})
	row, err := testHandler.Queries.GetAgentTask(t.Context(), parseUUID(task.id))
	if err != nil || row.Status != "failed" || row.FailureReason.String != "invalid_task_identity" {
		t.Fatalf("withdrawn task survived refresh: %s %s %v", row.Status, row.FailureReason.String, err)
	}
}
