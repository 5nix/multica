package handler

import (
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/teamfallback"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
	"github.com/multica-ai/multica/server/pkg/taskfailure"
)

func TestTeamClaudeQuotaRelease(t *testing.T) {
	for _, tc := range []string{"project", "old client", "tool activity", "writer busy", "changed file", "unrelated error", "last row"} {
		t.Run(tc, func(t *testing.T) {
			f := newNativeFallback(t, true)
			f.primary.Model = "claude-test"
			dbfx.Exec(t, "UPDATE agent SET model=$2 WHERE id=$1", f.agent, f.primary.Model)
			dbfx.Exec(t, "UPDATE team_agent_fallback SET rows=$2 WHERE agent_id=$1", f.agent, []teamfallback.Row{f.primary, f.backup})
			dbfx.Exec(t, "UPDATE agent_runtime SET provider='claude' WHERE id=$1", f.primary.RuntimeID)
			f.recoverPrimary(t)
			project := dbfx.Project(t, "Quota checkout")
			linkBoardOrigin(t, project)
			issueID := createIssueForTest(t, map[string]any{"title": "Apply edit", "status": "todo", "project_id": project, "assignee_type": "agent", "assignee_id": f.agent}).ID
			dbfx.Cleanup(t, "DELETE FROM agent_task_queue WHERE issue_id=$1", issueID)
			dbfx.Cleanup(t, "DELETE FROM task_token WHERE workspace_id=$1 AND agent_id=$2", testWorkspaceID, f.agent)
			f.capabilities = "project-handoff-v2,task-scoped-repos-v1"
			if tc != "old client" {
				f.capabilities += "," + protocol.DaemonCapabilityClaudeQuotaReleaseV1
			}
			task := nativeFallbackTask{issue: issueID}
			dbfx.QueryRow(t, "SELECT id FROM agent_task_queue WHERE issue_id=$1", issueID).Scan(&task.id)
			claim := f.deliver(t, task, f.primary, true)
			if tc == "old client" {
				if claim.ExecutionReleaseSupported || claim.ProjectHandoff != nil {
					t.Fatal("unexpected grant for legacy daemon")
				}
				return
			}
			if !claim.ExecutionReleaseSupported || !claim.ProjectHandoff.Valid() {
				t.Fatal("missing release grant")
			}
			deny := func(c AgentTaskResponse) {
				t.Helper()
				body := map[string]any{"runtime_id": c.RuntimeID, "dispatched_at": *c.DispatchedAt, "capabilities": []string{protocol.DaemonCapabilityProjectHandoffV2, protocol.DaemonCapabilityTaskSupplementV1}}
				start := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+c.ID+"/start", body)
				testutil.Call(t, testHandler.StartTask, withURLParam(start, "taskId", c.ID)).Want(http.StatusOK)
				if tc == "changed file" {
					c.ProjectHandoff.Files = []protocol.ProjectEdit{{Path: "draft.md", Created: true, Content: []byte("unexpected")}}
				}
				detail := "You've hit your limit · resets 5pm (UTC)"
				if tc == "unrelated error" {
					detail = "permission denied"
				}
				report := protocol.TaskFailRequest{RuntimeID: c.RuntimeID, DispatchedAt: *c.DispatchedAt, Error: detail,
					FailureReason: taskfailure.ReasonAgentProviderQuotaLimit.String(), NoToolCallsStarted: tc != "tool activity",
					WorkDir: "/tmp/tasks/" + c.ID, SessionID: "new-" + c.ID,
					ExecutionRelease: &protocol.TaskExecutionRelease{RuntimeID: c.RuntimeID, DispatchedAt: *c.DispatchedAt, ScratchTaskID: c.ID, ProcessStopped: true, WriterReleased: tc != "writer busy", ProjectHandoff: c.ProjectHandoff, ProjectEditDigest: c.ProjectHandoff.Digest()}}
				for range 2 {
					fail := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+c.ID+"/fail", report)
					testutil.Call(t, testHandler.FailTask, withURLParam(fail, "taskId", c.ID)).Want(http.StatusOK)
				}
			}
			deny(claim)
			if tc != "project" && tc != "last row" {
				if taskCountFor(t, issueID, f.agent) != 1 {
					t.Fatal("unsafe replay")
				}
				return
			}
			if taskCountFor(t, issueID, f.agent) != 2 {
				t.Fatal("expected one successor")
			}
			dbfx.QueryRow(t, "SELECT id FROM agent_task_queue WHERE retry_of_task_id=$1 AND status='queued'", claim.ID).Scan(&task.id)
			next := f.deliver(t, task, f.backup, false)
			if next.PriorWorkDir != "" || next.PriorSessionID != "" || next.ProjectHandoffDigest != claim.ProjectHandoff.Digest() {
				t.Fatal("backup did not receive a clean checkout of the original commit")
			}
			if tc == "last row" {
				deny(next)
				if dbfx.Count(t, "SELECT count(*) FROM team_task_fallback WHERE root_task_id=$1 AND waiting", claim.ID) != 1 || claimProjectWork(t, f.backup.RuntimeID, true) != nil {
					t.Fatal("last exhausted row must wait for quota recovery")
				}
			}
		})
	}
}
