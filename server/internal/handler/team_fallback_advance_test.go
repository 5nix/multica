package handler

import (
	"net/http"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/teamfallback"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
	"github.com/multica-ai/multica/server/pkg/taskfailure"
)

func TestTeamFallbackAdvance(t *testing.T) {
	for _, phase := range []string{"before start", "after start"} {
		for _, tc := range []struct {
			name                                                 string
			revokePrimary, deleteBackup, revokeLast, offlineLast bool
		}{
			{name: "B revoked"},
			{name: "B deleted", deleteBackup: true},
			{name: "A revoked", revokePrimary: true},
			{name: "B and C revoked", revokeLast: true},
			{name: "B revoked C offline", offlineLast: true},
		} {
			t.Run(phase+"/"+tc.name, func(t *testing.T) {
				f := newNativeFallback(t, true)
				f.recoverPrimary(t)
				last := teamfallback.Row{
					RuntimeID: dbfx.Runtime(t, "Third", testutil.Cols{"provider": "codex"}),
					Model:     "third-test", ThinkingLevel: "medium",
				}
				dbfx.Exec(t, `UPDATE team_agent_fallback SET rows=$3 WHERE workspace_id=$1 AND agent_id=$2`,
					testWorkspaceID, f.agent, []teamfallback.Row{f.primary, f.backup, last})

				owner, _ := createEphemeralMember(t, testWorkspaceID, "runtime-owner", "member")
				share := func(row teamfallback.Row) {
					dbfx.Exec(t, `UPDATE agent_runtime SET owner_id=$2, shared_with=ARRAY[$3::uuid] WHERE id=$1`, row.RuntimeID, owner, testUserID)
				}
				revoke := func(row teamfallback.Row) {
					dbfx.Exec(t, `UPDATE agent_runtime SET shared_with='{}' WHERE id=$1`, row.RuntimeID)
				}
				primaryOwner := testUserID
				if tc.revokePrimary {
					share(f.primary)
					primaryOwner = owner
				} else {
					share(f.backup)
				}
				if tc.revokeLast {
					share(last)
				}
				task := f.assign(t, f.primary)
				claim := newRequestAs(primaryOwner, http.MethodPost, "/api/daemon/runtimes/"+f.primary.RuntimeID+"/tasks/claim", nil)
				var resp struct {
					Task *AgentTaskResponse `json:"task"`
				}
				testutil.Call(t, testHandler.ClaimTaskByRuntime, withURLParam(claim, "runtimeId", f.primary.RuntimeID)).Want(http.StatusOK).JSON(&resp)
				if resp.Task == nil || resp.Task.ID != task.id || resp.Task.RuntimeID != f.primary.RuntimeID {
					t.Fatal("expected A to claim the original task")
				}
				id := parseUUID(task.id)
				svc := testHandler.TaskService
				if phase == "after start" {
					if _, err := svc.StartTask(t.Context(), id); err != nil {
						t.Fatal(err)
					}
				}
				release := nativeRelease(t, task)
				switch {
				case tc.revokePrimary:
					revoke(f.primary)
				case tc.deleteBackup:
					dbfx.Exec(t, `DELETE FROM agent_runtime WHERE id=$1`, f.backup.RuntimeID)
				default:
					revoke(f.backup)
				}
				if tc.revokeLast {
					revoke(last)
				}
				if tc.offlineLast {
					dbfx.Exec(t, `UPDATE agent_runtime SET status='offline', last_seen_at=now()-interval '1 hour' WHERE id=$1`, last.RuntimeID)
				}

				reportAdvanceQuota(t, task, primaryOwner, phase, release)

				if tc.revokePrimary || tc.revokeLast {
					if n := taskCountFor(t, task.issue, f.agent); n != 1 {
						t.Fatalf("expected only the original task, got %d tasks", n)
					}
					if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE id=$1 AND runtime_id=$2 AND status IN ('failed','cancelled','dispatched')`, id, f.primary.RuntimeID); n != 1 {
						t.Fatal("unexpected original task state after revocation")
					}
					return
				}
				if n := taskCountFor(t, task.issue, f.agent); n != 2 {
					t.Fatalf("expected original task and one successor, got %d tasks", n)
				}
				child := nativeFallbackTask{issue: task.issue}
				dbfx.QueryRow(t, `SELECT q.id FROM agent_task_queue q JOIN team_task_fallback f ON f.task_id=q.id
					WHERE q.retry_of_task_id=$1 AND f.root_task_id=$1 AND f.row_index=2 AND q.runtime_id=$2
					AND q.status='queued' AND q.force_fresh_session AND f.waiting=$3`, id, last.RuntimeID, tc.offlineLast).Scan(&child.id)
				if tc.offlineLast {
					got, err := svc.ClaimTaskForRuntime(t.Context(), parseUUID(last.RuntimeID))
					if err != nil || got != nil {
						t.Fatalf("offline C claimed=%v err=%v", got != nil, err)
					}
					dbfx.Exec(t, `UPDATE agent_runtime SET status='online', last_seen_at=now() WHERE id=$1`, last.RuntimeID)
				}
				f.deliver(t, child, last, true)
			})
		}
	}
}

func reportAdvanceQuota(t *testing.T, task nativeFallbackTask, primaryOwner, phase string, release *protocol.TaskExecutionRelease) {
	t.Helper()
	if phase == "before start" {
		observed := time.Now().UTC()
		snapshot := map[string]any{
			"source": "native", "observed_at": observed,
			"windows": []map[string]any{{"kind": "weekly", "status": "rejected"}},
		}
		dbfx.Exec(t, `INSERT INTO runtime_rate_limit(runtime_id,workspace_id,snapshot,observed_at) VALUES($1,$2,$3,$4)`, release.RuntimeID, testWorkspaceID, snapshot, observed)
		dbfx.Cleanup(t, `DELETE FROM runtime_rate_limit WHERE runtime_id=$1 AND workspace_id=$2`, release.RuntimeID, testWorkspaceID)
		for range 2 {
			start := newRequestAs(primaryOwner, http.MethodPost, "/api/daemon/tasks/"+task.id+"/start", map[string]string{
				"runtime_id": release.RuntimeID, "dispatched_at": release.DispatchedAt,
			})
			testutil.Call(t, testHandler.StartTask, withURLParam(start, "taskId", task.id)).Want(http.StatusConflict)
		}
	} else {
		report := protocol.TaskFailRequest{
			Error: "quota exhausted", FailureReason: taskfailure.ReasonAgentProviderQuotaLimit.String(),
			NoToolCallsStarted: true, ExecutionRelease: release,
		}
		for i := range 2 {
			_, changed, err := testHandler.TaskService.FailTaskWithTransition(t.Context(), parseUUID(task.id), report)
			if err != nil || changed != (i == 0) {
				t.Fatalf("report %d transition=%v err=%v", i, changed, err)
			}
		}
	}
}
