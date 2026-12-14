package handler

import (
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/teamfallback"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
	"github.com/multica-ai/multica/server/pkg/taskfailure"
)

func claimScratchIssue(t *testing.T, f nativeFallbackFixture, task nativeFallbackTask, batch bool) AgentTaskResponse {
	t.Helper()
	runtimeID := f.primary.RuntimeID
	base := "/api/daemon/runtimes/" + runtimeID + "/tasks/"
	poll := newOwnerDaemonRequest(http.MethodGet, base+"pending", nil)
	var pending []AgentTaskResponse
	testutil.Call(t, testHandler.ListPendingTasksByRuntime, withURLParam(poll, "runtimeId", runtimeID)).Want(http.StatusOK).JSON(&pending)
	if len(pending) != 1 || pending[0].ID != task.id {
		t.Fatalf("expected only task %s pending on %s", task.id, runtimeID)
	}

	return f.deliver(t, task, f.primary, batch)
}

func (f *nativeFallbackFixture) useTrae(t *testing.T, row *teamfallback.Row) {
	t.Helper()
	dbfx.Exec(t, `UPDATE agent_runtime SET provider='traecli' WHERE id=$1`, row.RuntimeID)
	row.Model, row.ThinkingLevel = "", ""
	if row == &f.primary {
		dbfx.Exec(t, `UPDATE agent SET model=NULL,thinking_level=NULL WHERE id=$1`, f.agent)
	}
	dbfx.Exec(t, `UPDATE team_agent_fallback SET rows=$2 WHERE agent_id=$1`, f.agent, []teamfallback.Row{f.primary, f.backup})
}

func startScratchDisconnect(t *testing.T, claim AgentTaskResponse, owner string) protocol.TaskFailRequest {
	t.Helper()
	if !claim.ExecutionReleaseSupported || claim.DispatchedAt == nil || *claim.DispatchedAt == "" || claim.AuthToken == "" || claim.ProjectID != "" || claim.Agent == nil || claim.Agent.Model != "" || claim.Agent.ThinkingLevel != "" {
		t.Fatalf("expected an authorized projectless Trae claim with default settings and release support for %s", claim.ID)
	}
	return startTraeDisconnect(t, claim, owner)
}

func startTraeDisconnect(t *testing.T, claim AgentTaskResponse, owner string) protocol.TaskFailRequest {
	t.Helper()
	body := map[string]any{"runtime_id": claim.RuntimeID, "dispatched_at": *claim.DispatchedAt}
	if claim.ProjectHandoffDigest != "" {
		body["capabilities"] = []string{protocol.DaemonCapabilityProjectHandoffV2}
	}
	start := newRequestAs(owner, http.MethodPost, "/api/daemon/tasks/"+claim.ID+"/start", body)
	testutil.Call(t, testHandler.StartTask, withURLParam(start, "taskId", claim.ID)).Want(http.StatusOK)
	const disconnect = `traecli session/prompt failed: session/prompt: Internal error (code=-32603, data={"message":"stream disconnected before completion: llm response empty stream","trae_error_info":"other","trae_stream_errors":[{"trae_error_info":{"response_stream_disconnected":{"http_status_code":200}}}]})`
	reason := taskfailure.Classify(disconnect)
	if !taskfailure.IsTraePromptStreamDisconnect(disconnect) || reason != taskfailure.ReasonAgentProviderNetwork {
		t.Fatalf("invalid Trae disconnect fixture, classified as %s", reason)
	}
	return protocol.TaskFailRequest{
		RuntimeID: claim.RuntimeID, DispatchedAt: *claim.DispatchedAt,
		Error: disconnect, FailureReason: reason.String(), NoToolCallsStarted: true,
		WorkDir: "/tmp/multica/tasks/" + claim.ID, SessionID: "trae-" + claim.ID,
		ExecutionRelease: &protocol.TaskExecutionRelease{
			RuntimeID: claim.RuntimeID, DispatchedAt: *claim.DispatchedAt,
			ProcessStopped: true, WriterReleased: true, ScratchTaskID: claim.ID,
		},
	}
}

func TestTeamFallbackScratchTraeDisconnect(t *testing.T) {
	for _, tc := range []string{"single", "batch", "missing scratch id", "wrong scratch id", "branch", "durable path", "unknown tool activity", "project added", "missing directory", "unrelated failure"} {
		t.Run(tc, func(t *testing.T) {
			f := newNativeFallback(t, true)
			f.useTrae(t, &f.primary)
			f.recoverPrimary(t)
			task := f.assign(t, f.primary)
			claim := claimScratchIssue(t, f, task, tc == "batch")
			base := "/api/daemon/tasks/" + task.id + "/"
			report := startScratchDisconnect(t, claim, testUserID)
			switch tc {
			case "missing scratch id":
				report.ExecutionRelease.ScratchTaskID = ""
			case "wrong scratch id":
				report.ExecutionRelease.ScratchTaskID = task.issue
			case "branch":
				report.BranchName = "feature/scratch"
			case "durable path":
				report.DurableWorkDir = "/workspace/project"
			case "project added":
				project := dbfx.Project(t, "Project after dispatch")
				dbfx.Exec(t, `UPDATE issue SET project_id=$2 WHERE id=$1`, task.issue, project)
			case "missing directory":
				report.WorkDir, report.ExecutionRelease.ScratchTaskID = "", ""
			case "unrelated failure":
				report.Error = "connection reset"
			case "unknown tool activity":
				report.NoToolCallsStarted = false
			}
			for i := 0; i < 2; i++ {
				fail := newOwnerDaemonRequest(http.MethodPost, base+"fail", report)
				testutil.Call(t, testHandler.FailTask, withURLParam(fail, "taskId", task.id)).Want(http.StatusOK)
			}
			parent, err := testHandler.Queries.GetAgentTask(t.Context(), parseUUID(task.id))
			if err != nil {
				t.Fatal(err)
			}
			if parent.Status != "failed" || parent.FailureReason.String != report.FailureReason || parent.WorkDir.String != report.WorkDir || parent.SessionID.String != report.SessionID {
				t.Fatalf("parent status=%s reason=%s work_dir=%q session_id=%q", parent.Status, parent.FailureReason.String, parent.WorkDir.String, parent.SessionID.String)
			}
			children := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE retry_of_task_id=$1`, task.id)
			if tc != "single" && tc != "batch" {
				if children != 0 {
					t.Fatalf("unsafe retry created %d children", children)
				}
				return
			}
			if children != 1 {
				t.Fatalf("got %d retry children, want exactly one", children)
			}
			if dbfx.Count(t, `SELECT count(*) FROM agent_task_queue q JOIN team_task_fallback f ON f.task_id=q.id
				WHERE q.retry_of_task_id=$1 AND f.root_task_id=$1 AND f.row_index=0
				AND q.issue_id=$2 AND q.agent_id=$3 AND q.runtime_id=$4
				AND q.status='deferred' AND q.fire_at IS NOT NULL AND q.force_fresh_session
				AND f.release_runtime_id IS NULL AND f.release_dispatched_at IS NULL
				AND q.work_dir IS NULL AND q.session_id IS NULL`, task.id, task.issue, f.agent, f.primary.RuntimeID) != 1 {
				t.Fatal("expected a deferred retry on the primary with a fresh session and no inherited work directory or session ID")
			}
			// Advance the clock through both same-row retries and verify that
			// the next dispatch uses the backup, without the parent's session.
			for retry := 1; retry <= 2; retry++ {
				dbfx.QueryRow(t, `SELECT id FROM agent_task_queue WHERE retry_of_task_id=$1 AND status='deferred'`, task.id).Scan(&task.id)
				dbfx.Exec(t, `UPDATE agent_task_queue SET fire_at=now()-interval '1 second' WHERE id=$1`, task.id)
				claim := f.deliver(t, task, f.primary, true)
				report := startScratchDisconnect(t, claim, testUserID)
				fail := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+task.id+"/fail", report)
				testutil.Call(t, testHandler.FailTask, withURLParam(fail, "taskId", task.id)).Want(http.StatusOK)
			}
			dbfx.QueryRow(t, `SELECT id FROM agent_task_queue WHERE retry_of_task_id=$1 AND status='queued'
				AND runtime_id=$2 AND force_fresh_session AND work_dir IS NULL AND session_id IS NULL`, task.id, f.backup.RuntimeID).Scan(&task.id)
			f.deliver(t, task, f.backup, false)
		})
	}
}
