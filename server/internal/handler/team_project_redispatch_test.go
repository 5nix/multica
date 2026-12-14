package handler

import (
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func TestTeamProjectRedispatch(t *testing.T) {
	for _, entry := range []string{"task rerun", "issue rerun", "task reassign", "issue update", "batch update"} {
		for _, scenario := range []string{"recovered before request", "offline at enqueue", "offline before claim", "revoked before claim"} {
			t.Run(entry+"/"+scenario, func(t *testing.T) {
				f := newFallbackChat(t, true)
				f.capabilities = "task-scoped-repos-v1"
				user := uuidToString(f.member.UserID)
				project := dbfx.Project(t, "Redispatch", testutil.Cols{"visibility": projectaccess.VisibilityPrivate})
				addProjectMemberRow(t, project, testUserID)
				addProjectMemberRow(t, project, user)
				dbfx.Insert(t, "project_resource", testutil.Cols{
					"project_id": project, "workspace_id": testWorkspaceID, "position": 0,
					"resource_type": "github_repo", "resource_ref": `{"url":"` + entryProjectRepo + `"}`,
				})
				rerun := entry == "task rerun" || entry == "issue rerun"
				sourceAgent := f.agent
				if !rerun {
					sourceAgent = createHandlerTestAgent(t, "Original assignee", []byte("[]"))
				}
				issue := createIssueForTest(t, map[string]any{
					"title": "Review " + project, "project_id": project, "status": "todo",
					"assignee_type": "agent", "assignee_id": sourceAgent,
				})
				dbfx.Cleanup(t, "DELETE FROM comment WHERE issue_id=$1", issue.ID)
				dbfx.Cleanup(t, "DELETE FROM agent_task_queue WHERE issue_id=$1", issue.ID)
				source := nativeFallbackTask{issue: issue.ID}
				dbfx.QueryRow(t, `SELECT id FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2
					AND originator_user_id=$3 AND status='queued'`, issue.ID, sourceAgent, testUserID).Scan(&source.id)
				if rerun && scenario == "recovered before request" {
					f.deliver(t, source, f.backup, false)
					id := parseUUID(source.id)
					if _, err := testHandler.TaskService.StartTask(t.Context(), id); err != nil {
						t.Fatal(err)
					}
					if _, err := testHandler.TaskService.CompleteTask(t.Context(), id, completeResult(t, "Reviewed"), "backup-review", "/tmp/backup-review", "", false, "", ""); err != nil {
						t.Fatal(err)
					}
				}
				row := f.backup
				if scenario != "offline at enqueue" {
					f.recoverPrimary(t)
					row = f.primary
				}
				asMember := func(req *http.Request) *http.Request {
					return req.WithContext(middleware.SetMemberContext(req.Context(), testWorkspaceID, f.member))
				}
				var result AgentTaskResponse
				switch entry {
				case "task rerun":
					req := newRequestAs(user, http.MethodPost, "/api/tasks/"+source.id+"/rerun", nil)
					testutil.Call(t, testHandler.RerunTaskByUser, asMember(withURLParam(req, "taskId", source.id))).Want(http.StatusAccepted).JSON(&result)
				case "issue rerun":
					req := newRequestAs(user, http.MethodPost, "/api/issues/"+issue.ID+"/rerun", nil)
					testutil.Call(t, testHandler.RerunIssue, asMember(withURLParam(req, "id", issue.ID))).Want(http.StatusAccepted).JSON(&result)
				case "task reassign":
					var changed ReassignTaskResponse
					req := reassignTaskRequest(user, source.id, f.agent)
					testutil.Call(t, testHandler.ReassignTaskByUser, asMember(req)).Want(http.StatusOK).JSON(&changed)
					if !changed.AssigneeUpdated || changed.Coalesced || changed.CancelledTask.ID != source.id || changed.CancelledTask.ReassignedToTaskID != changed.Task.ID {
						t.Fatal("expected a direct replacement linked to the original task")
					}
					result = changed.Task
				case "issue update", "batch update":
					updates := map[string]string{"assignee_type": "agent", "assignee_id": f.agent}
					if entry == "issue update" {
						req := newRequestAs(user, http.MethodPut, "/api/issues/"+issue.ID, updates)
						testutil.Call(t, testHandler.UpdateIssue, asMember(withURLParam(req, "id", issue.ID))).Want(http.StatusOK)
					} else {
						req := newRequestAs(user, http.MethodPost, "/api/issues/batch-update", map[string]any{
							"issue_ids": []string{issue.ID}, "updates": updates,
						})
						testutil.Call(t, testHandler.BatchUpdateIssues, asMember(req)).Want(http.StatusOK)
					}
					dbfx.QueryRow(t, "SELECT id FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2 AND status='queued'", issue.ID, f.agent).Scan(&result.ID)
				}
				if result.ID == "" || result.ID == source.id || dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE issue_id=$1", issue.ID) != 2 ||
					dbfx.Count(t, "SELECT count(*) FROM issue WHERE id=$1 AND assignee_type='agent' AND assignee_id=$2", issue.ID, f.agent) != 1 {
					t.Fatal("expected one new task for the current agent assignee")
				}
				if entry == "task reassign" || rerun {
					want := "cancelled"
					if rerun && scenario == "recovered before request" {
						want = "completed"
					}
					if status := taskStatus(t, source.id); status != want {
						t.Fatalf("source status=%s, want %s", status, want)
					}
				}
				task, err := testHandler.Queries.GetAgentTask(t.Context(), parseUUID(result.ID))
				if err != nil {
					t.Fatal(err)
				}
				if task.Status != "queued" || task.AgentID != parseUUID(f.agent) || task.IssueID != parseUUID(issue.ID) ||
					task.ChatSessionID.Valid || task.ChatInputTaskID.Valid || task.OriginatorUserID != f.member.UserID || task.AccountableUserID != f.member.UserID {
					t.Fatalf("unexpected task %s status=%s agent=%s issue=%s originator=%s accountable=%s", result.ID, task.Status, uuidToString(task.AgentID), uuidToString(task.IssueID), uuidToString(task.OriginatorUserID), uuidToString(task.AccountableUserID))
				}
				if entry == "task rerun" && task.RerunOfTaskID != parseUUID(source.id) {
					t.Fatal("rerun lost its source")
				}
				if task.RuntimeID != parseUUID(row.RuntimeID) {
					t.Errorf("queued on %s, want %s", uuidToString(task.RuntimeID), row.RuntimeID)
				}
				switch scenario {
				case "offline at enqueue":
					f.recoverPrimary(t)
				case "offline before claim":
					dbfx.Exec(t, "UPDATE agent_runtime SET status='offline', last_seen_at=now()-interval '1 hour' WHERE id=$1", f.primary.RuntimeID)
					row = f.backup
				case "revoked before claim":
					dbfx.Exec(t, "DELETE FROM project_member WHERE project_id=$1 AND user_id=$2", project, user)
					resp := decodeBatchClaim(t, postBatchClaim(t, testWorkspaceID, []string{f.primary.RuntimeID, f.backup.RuntimeID}, 1))
					if len(resp.Tasks) != 0 || dbfx.Count(t, "SELECT count(*) FROM task_token WHERE task_id=$1", result.ID) != 0 {
						t.Fatal("revoked member's replacement received a delivery or token")
					}
					return
				}
				got := f.deliver(t, nativeFallbackTask{issue: issue.ID, id: result.ID}, row, scenario == "offline before claim")
				if got.InitiatorType != "member" || got.InitiatorID != user || got.AccountableUserID != user {
					t.Fatalf("claim initiator=%s/%s accountable=%s, want member %s", got.InitiatorType, got.InitiatorID, got.AccountableUserID, user)
				}
				if got.ProjectID != project || len(got.Repos) != 1 || got.Repos[0].URL != entryProjectRepo {
					t.Fatalf("claim lost project %s or its repository", project)
				}
				if got.ChatSessionID != "" || got.ChatMessage != "" || got.ChatSkillMessage != nil || got.PriorSessionID != "" || got.PriorWorkDir != "" {
					t.Fatal("project task inherited a private chat or another runtime's session")
				}
			})
		}
	}
}

func TestTeamProjectRedispatchRejectsPrivateChat(t *testing.T) {
	f := newFallbackChat(t, true)
	const message = "Private draft"
	chat := f.send(t, message, f.backup)
	f.recoverPrimary(t)
	target := createHandlerTestAgent(t, "Replacement", []byte("[]"))
	issue := createIssueForTest(t, map[string]any{
		"title": "Shared review", "project_id": dbfx.Project(t, "Shared review"), "status": "todo",
		"assignee_type": "agent", "assignee_id": f.agent, "allow_duplicate": true,
	})
	dbfx.Cleanup(t, "DELETE FROM agent_task_queue WHERE issue_id=$1", issue.ID)
	var original string
	dbfx.QueryRow(t, "SELECT id FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2 AND runtime_id=$3", issue.ID, f.agent, f.primary.RuntimeID).Scan(&original)
	req := newRequest(http.MethodPost, "/api/issues/"+issue.ID+"/rerun", map[string]string{"task_id": chat.id})
	testutil.Call(t, testHandler.RerunIssue, withURLParam(req, "id", issue.ID)).Want(http.StatusBadRequest)
	req = newRequest(http.MethodPost, "/api/tasks/"+chat.id+"/rerun", nil)
	testutil.Call(t, testHandler.RerunTaskByUser, withChatTestWorkspaceCtx(t, withURLParam(req, "taskId", chat.id))).Want(http.StatusBadRequest)
	testutil.Call(t, testHandler.ReassignTaskByUser, withChatTestWorkspaceCtx(t, reassignTaskRequest(testUserID, chat.id, target))).Want(http.StatusBadRequest)
	if taskStatus(t, original) != "queued" || taskCountFor(t, issue.ID, f.agent) != 1 ||
		dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE agent_id=$1", target) != 0 {
		t.Fatal("private source changed the project queue or created a replacement")
	}
	f.claim(t, chat, f.backup, false, message)
}
