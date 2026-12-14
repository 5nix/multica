package handler

import (
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestTeamProjectDeferredAgentBoard(t *testing.T) {
	for _, change := range []string{"private then shared again", "retain one member", "archive then restore"} {
		t.Run(change, func(t *testing.T) {
			update := func(agent string, body map[string]any) {
				t.Helper()
				req := newRequest(http.MethodPut, "/api/agents/"+agent, body)
				testutil.Call(t, testHandler.UpdateAgent, withURLParam(req, "id", agent)).Want(http.StatusOK)
			}
			share := func(agent string) {
				t.Helper()
				update(agent, map[string]any{"permission_mode": "public_to", "invocation_targets": []map[string]string{{"target_type": "workspace"}}})
			}
			sharedAgent := func() nativeFallbackFixture {
				t.Helper()
				f := newNativeFallback(t, true)
				f.useTrae(t, &f.primary)
				f.recoverPrimary(t)
				dbfx.Cleanup(t, "DELETE FROM agent_invocation_target WHERE agent_id=$1", f.agent)
				dbfx.Cleanup(t, "DELETE FROM task_token WHERE agent_id=$1", f.agent)
				share(f.agent)
				return f
			}
			f := sharedAgent()
			member, _ := createEphemeralMember(t, testWorkspaceID, "board-author", "member")
			project := dbfx.Project(t, "Shared board")
			addSecondProjectRepo(t, project, boardRepoURL, "0123456789abcdef0123456789abcdef01234567")
			dbfx.Cleanup(t, "DELETE FROM project_resource WHERE project_id=$1", project)

			type draft struct {
				member, issue, first, retry, runtime string
				report                               protocol.TaskFailRequest
			}
			fail := func(d draft) {
				t.Helper()
				req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+d.first+"/fail", d.report)
				testutil.Call(t, testHandler.FailTask, withURLParam(req, "taskId", d.first)).Want(http.StatusOK)
			}
			release := func(agent nativeFallbackFixture, author, title string) draft {
				t.Helper()
				issue := createIssueForTest(t, map[string]any{"title": title, "allow_duplicate": true, "status": "todo", "project_id": project})
				dbfx.Cleanup(t, "DELETE FROM agent_task_queue WHERE issue_id=$1", issue.ID)
				req := newRequestAs(author, http.MethodPut, "/api/issues/"+issue.ID, map[string]string{"assignee_type": "agent", "assignee_id": agent.agent})
				testutil.Call(t, testHandler.UpdateIssue, chatPendingCtxAs(t, withURLParam(req, "id", issue.ID), author)).Want(http.StatusOK)
				got := claimProjectWork(t, agent.primary.RuntimeID, true)
				if got == nil || got.IssueID != issue.ID || got.ProjectID != project || got.InitiatorID != author || got.DispatchedAt == nil || !got.ProjectHandoff.Valid() || !got.ProjectCreateSupported || !got.ExecutionReleaseSupported || got.PriorSessionID != "" || got.PriorWorkDir != "" || got.ProjectHandoffDigest != "" || len(got.ProjectHandoff.Files) != 0 {
					t.Fatalf("missing clean member assignment for %s", title)
				}
				d := draft{member: author, issue: issue.ID, first: got.ID, runtime: got.RuntimeID, report: startTraeDisconnect(t, *got, testUserID)}
				got.ProjectHandoff.Files = []protocol.ProjectEdit{{Path: "draft.md", Created: true, Content: []byte(title)}}
				d.report.ExecutionRelease.ProjectHandoff = got.ProjectHandoff
				d.report.ExecutionRelease.ProjectEditDigest = got.ProjectHandoff.Digest()
				fail(d)
				dbfx.QueryRow(t, `SELECT q.id FROM agent_task_queue q JOIN team_task_fallback f ON f.task_id=q.id
      WHERE q.retry_of_task_id=$1 AND q.issue_id=$2 AND q.agent_id=$3 AND q.status='deferred'
      AND f.project_handoff IS NOT NULL`, d.first, d.issue, agent.agent).Scan(&d.retry)
				dbfx.Exec(t, "UPDATE agent_task_queue SET fire_at=now()+interval '1 hour' WHERE id=$1", d.retry)
				return d
			}
			revoked := release(f, member, "First draft")
			independent := release(sharedAgent(), member, "Separate agent draft")
			var retained draft
			switch change {
			case "private then shared again":
				update(f.agent, map[string]any{"permission_mode": "private"})
			case "retain one member":
				peer, _ := createEphemeralMember(t, testWorkspaceID, "board-peer", "member")
				retained = release(f, peer, "Retained draft")
				update(f.agent, map[string]any{"permission_mode": "public_to", "invocation_targets": []map[string]string{{"target_type": "member", "target_id": peer}}})
			case "archive then restore":
				req := newRequest(http.MethodPost, "/api/agents/"+f.agent+"/archive", nil)
				testutil.Call(t, testHandler.ArchiveAgent, withURLParam(req, "id", f.agent)).Want(http.StatusOK)
			}
			want := "failed"
			if change == "archive then restore" {
				want = "cancelled"
			}
			if status := taskStatus(t, revoked.retry); status != want {
				t.Errorf("revoked retry is %s before access returns, want %s", status, want)
			}
			switch change {
			case "private then shared again":
				share(f.agent)
			case "archive then restore":
				req := newRequest(http.MethodPost, "/api/agents/"+f.agent+"/restore", nil)
				testutil.Call(t, testHandler.RestoreAgent, withURLParam(req, "id", f.agent)).Want(http.StatusOK)
			}

			fail(revoked)
			due := func(d draft) {
				dbfx.Exec(t, "UPDATE agent_task_queue SET fire_at=now()-interval '1 second' WHERE id=$1 AND status='deferred'", d.retry)
			}
			due(revoked)
			for _, runtime := range []string{f.primary.RuntimeID, f.backup.RuntimeID} {
				if got := claimProjectWork(t, runtime, true); got != nil {
					t.Errorf("unexpected delivery %s after access change", got.ID)
				}
			}
			if taskStatus(t, revoked.first) != "failed" || taskStatus(t, revoked.retry) != want || taskCountFor(t, revoked.issue, f.agent) != 2 || dbfx.Count(t, "SELECT count(*) FROM task_token WHERE task_id=$1", revoked.retry) != 0 {
				t.Error("late release or claim revived revoked work")
			}
			if dbfx.Count(t, `SELECT count(*) FROM team_task_fallback WHERE task_id IN ($1,$2)
    AND (project_handoff IS NOT NULL OR release_project IS NOT NULL)`, revoked.first, revoked.retry) != 0 {
				t.Error("revoked chain retained project edits")
			}

			resume := func(d draft) {
				t.Helper()
				if status := taskStatus(t, d.retry); status != "deferred" {
					t.Fatalf("authorized retry %s is %s before its deadline", d.retry, status)
				}
				due(d)
				got := claimProjectWork(t, d.runtime, true)
				if got == nil || got.ID != d.retry || got.IssueID != d.issue || got.ProjectID != project || got.InitiatorID != d.member || got.DispatchedAt == nil || got.ProjectHandoffDigest != d.report.ExecutionRelease.ProjectEditDigest || (got.ProjectHandoff != nil && len(got.ProjectHandoff.Files) != 0) {
					t.Fatalf("missing authorized retry or premature draft disclosure for %s", d.issue)
				}
				req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+got.ID+"/start", map[string]any{"runtime_id": d.runtime, "dispatched_at": *got.DispatchedAt, "capabilities": []string{protocol.DaemonCapabilityProjectHandoffV2}})
				var started AgentTaskResponse
				testutil.Call(t, testHandler.StartTask, withURLParam(req, "taskId", got.ID)).Want(http.StatusOK).JSON(&started)
				if started.Status != "running" || !started.ProjectHandoff.Valid() || len(started.ProjectHandoff.Files) != 1 || started.ProjectHandoff.Digest() != d.report.ExecutionRelease.ProjectEditDigest {
					t.Fatalf("authorized start lost or mixed drafts for %s", d.issue)
				}
			}
			if retained.retry != "" {
				resume(retained)
			} else {
				resume(release(f, member, "Fresh draft after restoration"))
			}
			resume(independent)
		})
	}
}
