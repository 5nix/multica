package handler

import (
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/teamquota"
)

func TestTeamFallbackWaitQuotaEvidence(t *testing.T) {
	for _, afterClaim := range []bool{false, true} {
		name := "queued"
		if afterClaim {
			name = "prelaunch"
		}
		t.Run(name, func(t *testing.T) {
			f := newNativeFallback(t, true)
			svc := testHandler.TaskService
			ctx := t.Context()
			rt := f.backup.RuntimeID
			dbfx.Cleanup(t, "DELETE FROM runtime_rate_limit WHERE runtime_id=$1", rt)
			observe := func(stamp time.Time, kind, status string, used int) {
				t.Helper()
				snapshot := map[string]any{"source": "native", "observed_at": stamp, "windows": []map[string]any{{"kind": kind, "status": status, "used_percent": used}}}
				dbfx.Exec(t, `INSERT INTO runtime_rate_limit(runtime_id, workspace_id, snapshot, observed_at)
    VALUES ($1,$2,$3,$4) ON CONFLICT(runtime_id) DO UPDATE SET snapshot=EXCLUDED.snapshot, observed_at=EXCLUDED.observed_at, updated_at=now()`, rt, testWorkspaceID, snapshot, stamp)
			}
			now := time.Now().UTC().Add(-time.Minute)
			var task nativeFallbackTask
			if afterClaim {
				task = f.assign(t, f.backup)
				f.deliver(t, task, f.backup, false)
				claim, err := testHandler.Queries.GetAgentTask(ctx, parseUUID(task.id))
				if err != nil {
					t.Fatal(err)
				}
				observe(now, "weekly", "rejected", 100)
				if changed, err := svc.SettleUnavailableFallback(ctx, claim); err != nil || !changed {
					t.Fatalf("settled=%v err=%v", changed, err)
				}
				parent := task.id
				dbfx.QueryRow(t, "SELECT id FROM agent_task_queue WHERE retry_of_task_id=$1 AND status='queued'", parent).Scan(&task.id)
			} else {
				observe(now, "weekly", "rejected", 100)
				task = f.assign(t, f.primary)
			}
			assertWaitNotices(t, task.id, testUserID, 1)
			waiting := func(reason string) {
				t.Helper()
				if got, err := svc.ClaimTaskForRuntime(ctx, parseUUID(rt)); err != nil || got != nil {
					t.Fatalf("%s resumed exhausted window: claimed=%v err=%v", reason, got != nil, err)
				}
			}
			observe(now.Add(-teamquota.MaxAge), "weekly", "rejected", 100)
			waiting("stale sample")
			observe(now.Add(time.Second), "session", "allowed", 1)
			waiting("unrelated window")
			observe(now.Add(2*time.Second), "weekly", "unknown", 0)
			waiting("failed read")
			observe(now, "weekly", "allowed", 20)
			waiting("same timestamp")
			dbfx.Exec(t, "DELETE FROM runtime_rate_limit WHERE runtime_id=$1", rt)
			waiting("missing report")
			assertWaitNotices(t, task.id, testUserID, 1)
			observe(now.Add(3*time.Second), "weekly", "allowed", 20)
			f.deliver(t, task, f.backup, true)
		})
	}
}
