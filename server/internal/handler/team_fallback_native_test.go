package handler

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/teamfallback"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
	"github.com/multica-ai/multica/server/pkg/taskfailure"
)

type nativeFallbackFixture struct {
	capabilities    string
	agent           string
	primary, backup teamfallback.Row
}

func newNativeFallback(t *testing.T, enabled bool) nativeFallbackFixture {
	t.Helper()
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	withFeatureFlag(t, testHandler, featureflags.TeamFallback, enabled)
	if testHandler.TaskService == nil || testHandler.TaskService.FeatureFlags != testHandler.FeatureFlags {
		t.Fatal("task service and handler must share the feature flag service")
	}
	primary := dbfx.Runtime(t, "Primary", testutil.Cols{"provider": "codex", "status": "offline", "last_seen_at": testutil.Raw("now() - interval '1 hour'")})
	backup := dbfx.Runtime(t, "Backup", testutil.Cols{"provider": "claude"})
	f := nativeFallbackFixture{
		primary: teamfallback.Row{RuntimeID: primary, Model: "gpt-test", ThinkingLevel: "low"},
		backup:  teamfallback.Row{RuntimeID: backup, Model: "claude-test", ThinkingLevel: "high"},
	}
	f.agent = dbfx.Agent(t, "Fallback "+primary, primary, testutil.Cols{"model": f.primary.Model, "thinking_level": f.primary.ThinkingLevel})
	dbfx.Exec(t, `INSERT INTO team_agent_fallback(workspace_id,agent_id,version,rows) VALUES ($1,$2,1,$3)`, testWorkspaceID, f.agent, []teamfallback.Row{f.primary, f.backup})
	dbfx.Cleanup(t, `DELETE FROM team_agent_fallback WHERE workspace_id=$1 AND agent_id=$2`, testWorkspaceID, f.agent)
	dbfx.Cleanup(t, `DELETE FROM team_task_fallback WHERE agent_id=$1`, f.agent)
	return f
}

func (f nativeFallbackFixture) recoverPrimary(t *testing.T) {
	t.Helper()
	dbfx.Exec(t, `UPDATE agent_runtime SET status='online',last_seen_at=now() WHERE id=$1`, f.primary.RuntimeID)
}

type nativeFallbackTask struct{ issue, id string }

func (f nativeFallbackFixture) assign(t *testing.T, want teamfallback.Row) nativeFallbackTask {
	t.Helper()
	issue := createIssueForTest(t, map[string]any{"title": "Assigned issue", "allow_duplicate": true, "status": "todo", "assignee_type": "agent", "assignee_id": f.agent})
	dbfx.Cleanup(t, `DELETE FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2`, issue.ID, f.agent)
	dbfx.Cleanup(t, `DELETE FROM task_token WHERE workspace_id=$1 AND agent_id=$2`, testWorkspaceID, f.agent)
	if n := taskCountFor(t, issue.ID, f.agent); n != 1 {
		t.Fatalf("assignment queued %d tasks, want one", n)
	}
	task := nativeFallbackTask{issue: issue.ID}
	var runtime string
	dbfx.QueryRow(t, `SELECT id,runtime_id FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2 AND status='queued'`, issue.ID, f.agent).Scan(&task.id, &runtime)
	if runtime != want.RuntimeID {
		t.Fatalf("queued on %s, want %s", runtime, want.RuntimeID)
	}
	return task
}

func (f nativeFallbackFixture) deliver(t *testing.T, task nativeFallbackTask, want teamfallback.Row, batch bool) AgentTaskResponse {
	t.Helper()
	var got *AgentTaskResponse
	if batch {
		w := postBatchClaimWithCapabilities(t, testWorkspaceID, []string{want.RuntimeID}, 1, f.capabilities)
		var resp struct {
			Tasks []AgentTaskResponse `json:"tasks"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &resp) != nil || len(resp.Tasks) != 1 {
			t.Fatalf("expected one batch delivery, HTTP %d, tasks %d", w.Code, len(resp.Tasks))
		}
		got = &resp.Tasks[0]
	} else {
		req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/runtimes/"+want.RuntimeID+"/tasks/claim", nil)
		req.Header.Set("X-Client-Capabilities", f.capabilities)
		var resp struct {
			Task *AgentTaskResponse `json:"task"`
		}
		testutil.Call(t, testHandler.ClaimTaskByRuntime, withURLParam(req, "runtimeId", want.RuntimeID)).Want(http.StatusOK).JSON(&resp)
		got = resp.Task
	}
	if got == nil || got.Agent == nil || got.AuthToken == "" {
		t.Fatal("missing task, agent or delivery token")
	}
	if got.ID != task.id || got.AgentID != f.agent || got.IssueID != task.issue || got.Agent.ID != f.agent || got.RuntimeID != want.RuntimeID || got.Agent.Model != want.Model || got.Agent.ThinkingLevel != want.ThinkingLevel {
		t.Fatalf("delivered task=%s issue=%s agent=%s runtime=%s model=%s thinking=%s, want %+v agent=%s row=%+v", got.ID, got.IssueID, got.Agent.ID, got.RuntimeID, got.Agent.Model, got.Agent.ThinkingLevel, task, f.agent, want)
	}
	return *got
}

func TestTeamFallbackNativeRecovery(t *testing.T) {
	f := newNativeFallback(t, true)
	old := f.assign(t, f.backup)
	f.recoverPrimary(t)
	f.deliver(t, old, f.backup, false)
	f.assign(t, f.primary)
}

func TestTeamFallbackNativeQueuedOffline(t *testing.T) {
	f := newNativeFallback(t, true)
	f.recoverPrimary(t)
	task := f.assign(t, f.primary)
	dbfx.Exec(t, `UPDATE agent_runtime SET status='offline',last_seen_at=now()-interval '1 hour' WHERE id=$1`, f.primary.RuntimeID)
	f.deliver(t, task, f.backup, true)
}

func TestTeamFallbackNativeBusy(t *testing.T) {
	f := newNativeFallback(t, true)
	f.recoverPrimary(t)
	first := f.assign(t, f.primary)
	f.deliver(t, first, f.primary, false)
	if _, err := testHandler.TaskService.StartTask(t.Context(), parseUUID(first.id)); err != nil {
		t.Fatal(err)
	}
	f.assign(t, f.primary)
	for _, row := range []teamfallback.Row{f.primary, f.backup} {
		task, err := testHandler.TaskService.ClaimTaskForRuntime(t.Context(), parseUUID(row.RuntimeID))
		if err != nil {
			t.Fatal(err)
		}
		if task != nil {
			t.Fatalf("busy agent dispatched task %s on %s", uuidToString(task.ID), row.RuntimeID)
		}
	}
}

func TestTeamFallbackNativeDisabled(t *testing.T) {
	f := newNativeFallback(t, false)
	task := f.assign(t, f.primary)
	f.recoverPrimary(t)
	f.deliver(t, task, f.primary, true)
}

func TestTeamFallbackNativeRemovedCandidate(t *testing.T) {
	f := newNativeFallback(t, true)
	task := f.assign(t, f.backup)
	dbfx.Exec(t, `UPDATE team_agent_fallback SET rows=rows-1,version=version+1 WHERE workspace_id=$1 AND agent_id=$2`, testWorkspaceID, f.agent)
	if got, _ := claimTaskByRuntimeForTest(t, f.backup.RuntimeID); got != nil {
		t.Fatalf("removed runtime received task %s", got.ID)
	}
	var issued bool
	dbfx.QueryRow(t, `SELECT EXISTS(SELECT 1 FROM task_token WHERE task_id=$1)`, task.id).Scan(&issued)
	if issued {
		t.Fatal("issued a token for a removed candidate")
	}
}

func TestTeamFallbackNativeCancel(t *testing.T) {
	f := newNativeFallback(t, true)
	task := f.assign(t, f.backup)
	req := newRequest(http.MethodPost, "/api/issues/"+task.issue+"/tasks/"+task.id+"/cancel", nil)
	var resp AgentTaskResponse
	testutil.Call(t, testHandler.CancelTask, withURLParams(req, "id", task.issue, "taskId", task.id)).Want(http.StatusOK).JSON(&resp)
	if resp.Status != "cancelled" || resp.CancelledBy == nil || resp.CancelledBy.ID != testUserID {
		t.Fatalf("cancel status=%s actor=%+v", resp.Status, resp.CancelledBy)
	}
	f.recoverPrimary(t)
	got := decodeBatchClaim(t, postBatchClaim(t, testWorkspaceID, []string{f.primary.RuntimeID, f.backup.RuntimeID}, 2))
	if len(got.Tasks) != 0 {
		t.Fatal("cancelled assignment was delivered")
	}
}

func TestTeamFallbackNativeNetworkRetry(t *testing.T) {
	f := newNativeFallback(t, true)
	f.useTrae(t, &f.backup)
	task := f.assign(t, f.backup)
	claim := f.deliver(t, task, f.backup, false)
	report := startScratchDisconnect(t, claim, testUserID)
	if _, _, err := testHandler.TaskService.FailTaskWithTransition(t.Context(), parseUUID(task.id), report); err != nil {
		t.Fatal(err)
	}
	retry := nativeFallbackTask{issue: task.issue}
	dbfx.QueryRow(t, `SELECT id FROM agent_task_queue WHERE retry_of_task_id=$1 AND issue_id=$2 AND agent_id=$3 AND status='deferred' AND fire_at IS NOT NULL`, task.id, task.issue, f.agent).Scan(&retry.id)
	dbfx.Exec(t, `UPDATE agent_task_queue SET fire_at=now()-interval '1 second' WHERE id=$1`, retry.id)
	f.deliver(t, retry, f.backup, true)
}

func nativeRelease(t *testing.T, task nativeFallbackTask) *protocol.TaskExecutionRelease {
	t.Helper()
	claim, err := testHandler.Queries.GetAgentTask(t.Context(), parseUUID(task.id))
	if err != nil {
		t.Fatal(err)
	}
	return &protocol.TaskExecutionRelease{RuntimeID: uuidToString(claim.RuntimeID), DispatchedAt: claim.DispatchedAt.Time.Format(time.RFC3339Nano), ProcessStopped: true, WriterReleased: true}
}

func TestTeamFallbackCodexSyntheticRelease(t *testing.T) {
	for _, reason := range []taskfailure.Reason{taskfailure.ReasonAgentProviderQuotaLimit, taskfailure.ReasonAgentProviderNetwork} {
		t.Run(reason.String(), func(t *testing.T) {
			f := newNativeFallback(t, true)
			f.recoverPrimary(t)
			task := f.assign(t, f.primary)
			claim := f.deliver(t, task, f.primary, false)
			if claim.ExecutionReleaseSupported || claim.DispatchedAt == nil {
				t.Fatal("expected a Codex claim without release support")
			}
			id := parseUUID(task.id)
			svc := testHandler.TaskService
			if _, err := svc.StartTask(t.Context(), id); err != nil {
				t.Fatal(err)
			}
			message := "quota exhausted"
			if reason == taskfailure.ReasonAgentProviderNetwork {
				message = "connection reset"
			}
			report := protocol.TaskFailRequest{
				RuntimeID: claim.RuntimeID, DispatchedAt: *claim.DispatchedAt,
				Error: message, FailureReason: reason.String(), NoToolCallsStarted: true, ExecutionRelease: nativeRelease(t, task),
			}
			for i := range 2 {
				current, changed, err := svc.FailTaskWithTransition(t.Context(), id, report)
				if err != nil || changed != (i == 0) || current == nil || current.Status != "failed" || current.FailureReason.String != reason.String() {
					t.Fatalf("Codex report %d transition=%v err=%v, expected terminal failure", i, changed, err)
				}
			}
			if n := taskCountFor(t, task.issue, f.agent); n != 1 {
				t.Fatalf("synthetic Codex release created a successor, got %d tasks", n)
			}
		})
	}
}

func TestTeamFallbackNativeTerminalEvidence(t *testing.T) {
	for _, tc := range []string{"released", "legacy", "writer held", "wrong generation", "wrong runtime", "prior tools", "cancel", "disabled", "no retry", "denied"} {
		t.Run(tc, func(t *testing.T) {
			f := newNativeFallback(t, true)
			f.useTrae(t, &f.primary)
			f.recoverPrimary(t)
			task := f.assign(t, f.primary)
			claim := f.deliver(t, task, f.primary, false)
			id := parseUUID(task.id)
			svc := testHandler.TaskService
			req := startScratchDisconnect(t, claim, testUserID)
			dbfx.Exec(t, `UPDATE team_task_fallback SET retries=2 WHERE task_id=$1`, id)
			switch tc {
			case "legacy":
				req.RuntimeID, req.DispatchedAt = "", ""
				req.ExecutionRelease = nil
			case "writer held":
				req.ExecutionRelease.WriterReleased = false
			case "wrong runtime":
				req.RuntimeID, req.DispatchedAt = "", ""
				req.ExecutionRelease.RuntimeID = f.backup.RuntimeID
			case "wrong generation":
				req.RuntimeID, req.DispatchedAt = "", ""
				req.ExecutionRelease.DispatchedAt = time.Unix(1, 0).Format(time.RFC3339Nano)
			case "prior tools":
				req.NoToolCallsStarted = false
			case "cancel":
				cancel := newRequest(http.MethodPost, "/api/issues/"+task.issue+"/tasks/"+task.id+"/cancel", nil)
				testutil.Call(t, testHandler.CancelTask, withURLParams(cancel, "id", task.issue, "taskId", task.id)).Want(http.StatusOK)
			case "disabled":
				withFeatureFlag(t, testHandler, featureflags.TeamFallback, false)
			case "no retry":
				dbfx.Exec(t, `UPDATE agent_task_queue SET max_attempts=1 WHERE id=$1`, id)
			case "denied":
				req.FailureReason = "agent_error.provider_auth_or_access"
			}
			stale := tc == "wrong generation" || tc == "wrong runtime"
			for i := 0; i < 2; i++ {
				current, transitioned, err := svc.FailTaskWithTransition(t.Context(), id, req)
				if stale && (current == nil || current.Status != "running") {
					t.Fatal("stale release settled the active dispatch")
				}
				if err != nil || transitioned != (i == 0 && tc != "cancel" && !stale) {
					t.Fatalf("report %d transition=%v err=%v", i, transitioned, err)
				}
			}
			children := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE retry_of_task_id=$1`, id)
			if tc != "released" {
				if children != 0 {
					t.Fatalf("unexpected retry for %s", tc)
				}
				return
			}
			if children != 1 {
				t.Fatalf("successors: %d", children)
			}
			child := nativeFallbackTask{issue: task.issue}
			dbfx.QueryRow(t, `SELECT q.id FROM agent_task_queue q JOIN team_task_fallback f ON f.task_id=q.id
     WHERE q.retry_of_task_id=$1 AND f.root_task_id=$1 AND f.version=1 AND f.row_index=1 AND q.force_fresh_session`, id).Scan(&child.id)
			if dbfx.Count(t, `SELECT count(*) FROM task_token WHERE task_id=$1`, id) != 0 {
				t.Fatal("old token survived transition")
			}
			f.deliver(t, child, f.backup, true)
		})
	}
}

func TestTeamFallbackNativeBeforeStart(t *testing.T) {
	f := newNativeFallback(t, true)
	f.recoverPrimary(t)
	task := f.assign(t, f.primary)
	f.deliver(t, task, f.primary, false)
	claim := nativeRelease(t, task)
	observed := time.Now().UTC()
	snapshot := map[string]any{"source": "native", "observed_at": observed, "windows": []map[string]any{{"kind": "weekly", "status": "rejected"}}}
	dbfx.Exec(t, `INSERT INTO runtime_rate_limit(runtime_id,workspace_id,snapshot,observed_at) VALUES($1,$2,$3,$4)`, f.primary.RuntimeID, testWorkspaceID, snapshot, observed)
	dbfx.Cleanup(t, `DELETE FROM runtime_rate_limit WHERE runtime_id=$1`, f.primary.RuntimeID)
	start := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+task.id+"/start", map[string]string{"runtime_id": claim.RuntimeID, "dispatched_at": claim.DispatchedAt})
	testutil.Call(t, testHandler.StartTask, withURLParam(start, "taskId", task.id)).Want(http.StatusConflict)
	child := nativeFallbackTask{issue: task.issue}
	dbfx.QueryRow(t, `SELECT id FROM agent_task_queue WHERE retry_of_task_id=$1 AND status='queued'`, task.id).Scan(&child.id)
	f.deliver(t, child, f.backup, true)
}
