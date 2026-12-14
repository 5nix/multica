package handler

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/testutil"
)

const (
	entryProjectRepo   = "https://github.com/example/project-entry"
	entryWorkspaceRepo = "https://github.com/example/workspace-default"
	entryMessage       = "Review the project changes"
)

type projectEntryRun struct {
	nativeFallbackTask
	autopilot, run string
}

func startProjectEntry(t *testing.T, f *fallbackChatFixture, entry, project string, denied bool) projectEntryRun {
	t.Helper()
	user := uuidToString(f.member.UserID)
	post := func(path string, body any) *http.Request {
		req := newRequestAs(user, http.MethodPost, path, body)
		return req.WithContext(middleware.SetMemberContext(req.Context(), testWorkspaceID, f.member))
	}
	if entry == "chat" {
		req := post("/api/chat/sessions", map[string]string{"agent_id": f.agent, "project_id": project, "title": "Project review"})
		result := testutil.Call(t, testHandler.CreateChatSession, req)
		if denied {
			result.Want(http.StatusNotFound)
			return projectEntryRun{}
		}
		var session ChatSessionResponse
		result.Want(http.StatusCreated).JSON(&session)
		dbfx.Cleanup(t, "DELETE FROM chat_session WHERE id=$1", session.ID)
		dbfx.Cleanup(t, "DELETE FROM chat_message WHERE chat_session_id=$1", session.ID)
		dbfx.Cleanup(t, "DELETE FROM agent_task_queue WHERE chat_session_id=$1", session.ID)
		if session.ProjectID == nil || *session.ProjectID != project || session.ID == f.session {
			t.Fatal("expected a separate project chat")
		}
		f.session = session.ID
		var sent SendChatMessageResponse
		testutil.Call(t, testHandler.SendChatMessage, f.messageRequest(map[string]string{"content": entryMessage})).Want(http.StatusCreated).JSON(&sent)
		return projectEntryRun{nativeFallbackTask: nativeFallbackTask{id: sent.TaskID}}
	}

	title := "Project review " + project
	req := post("/api/autopilots?workspace_id="+testWorkspaceID, map[string]string{
		"title": title, "description": entryMessage, "assignee_id": f.agent, "project_id": project,
		"execution_mode": entry, "issue_title_template": title,
	})
	result := testutil.Call(t, testHandler.CreateAutopilot, req)
	if denied {
		result.Want(http.StatusBadRequest)
		return projectEntryRun{}
	}
	var ap AutopilotResponse
	result.Want(http.StatusCreated).JSON(&ap)
	dbfx.Cleanup(t, "DELETE FROM autopilot WHERE id=$1", ap.ID)
	dbfx.Cleanup(t, "DELETE FROM autopilot_rule_version WHERE autopilot_id=$1", ap.ID)
	dbfx.Cleanup(t, "DELETE FROM autopilot_run WHERE autopilot_id=$1", ap.ID)
	dbfx.Cleanup(t, "DELETE FROM agent_task_queue WHERE agent_id=$1", f.agent)
	if ap.ProjectID == nil || *ap.ProjectID != project {
		t.Fatal("autopilot did not retain its project")
	}
	trigger := post("/api/autopilots/"+ap.ID+"/trigger?workspace_id="+testWorkspaceID, nil)
	var run AutopilotRunResponse
	testutil.Call(t, testHandler.TriggerAutopilot, withURLParam(trigger, "id", ap.ID)).Want(http.StatusOK).JSON(&run)
	var issue string
	if run.IssueID != nil {
		issue = *run.IssueID
		cleanupAutopilotChildIssue(t, issue)
	}
	if run.AutopilotID != ap.ID || run.Source != "manual" || run.TaskID == nil || (entry == "create_issue") != (run.IssueID != nil) {
		t.Fatalf("expected a manual %s task, got status=%s reason=%s", entry, run.Status, derefStr(run.ReasonCode))
	}
	return projectEntryRun{nativeFallbackTask: nativeFallbackTask{id: *run.TaskID, issue: issue}, autopilot: ap.ID, run: run.ID}
}

func TestTeamProjectEntryClaim(t *testing.T) {
	for _, entry := range []string{"chat", "run_only", "create_issue"} {
		for _, scenario := range []string{"primary", "offline at enqueue", "offline before claim", "workspace default", "not a member", "revoked before claim", "revoked before start", "all offline", "fallback disabled"} {
			t.Run(entry+"/"+scenario, func(t *testing.T) {
				f := newFallbackChat(t, scenario != "fallback disabled")
				if scenario != "fallback disabled" {
					f.capabilities = "task-scoped-repos-v1"
				}
				user := uuidToString(f.member.UserID)
				setHandlerTestWorkspaceRepos(t, []map[string]string{{"url": entryWorkspaceRepo}})
				denied := scenario == "not a member"
				visibility := projectaccess.VisibilityWorkspace
				if denied || scenario == "revoked before claim" || scenario == "revoked before start" || scenario == "offline before claim" {
					visibility = projectaccess.VisibilityPrivate
				}
				project := dbfx.Project(t, "Project entry", testutil.Cols{"visibility": visibility, "description": "Project instructions"})
				if visibility == projectaccess.VisibilityPrivate {
					addProjectMemberRow(t, project, testUserID)
					if !denied {
						addProjectMemberRow(t, project, user)
					}
				}
				wantRepo := entryWorkspaceRepo
				var base string
				if scenario == "offline before claim" {
					wantRepo = boardRepoURL
					base = linkBoardRepository(t, project)
				} else if scenario != "workspace default" {
					wantRepo = entryProjectRepo
					dbfx.Insert(t, "project_resource", testutil.Cols{
						"project_id": project, "workspace_id": testWorkspaceID, "position": 0,
						"resource_type": "github_repo", "resource_ref": `{"url":"` + entryProjectRepo + `"}`,
					})
				}
				row := f.primary
				if scenario == "all offline" {
					waitBackupOffline(t, f.nativeFallbackFixture)
				} else if scenario == "offline at enqueue" {
					row = f.backup
				} else {
					f.recoverPrimary(t)
				}
				run := startProjectEntry(t, &f, entry, project, denied)
				if denied {
					if dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE agent_id=$1", f.agent) != 0 {
						t.Fatal("denied project entry queued a task")
					}
					return
				}
				task, err := testHandler.Queries.GetAgentTask(t.Context(), parseUUID(run.id))
				if err != nil {
					t.Fatal(err)
				}
				if task.Status != "queued" || uuidToString(task.RuntimeID) != row.RuntimeID || task.OriginatorUserID != f.member.UserID || task.AccountableUserID != f.member.UserID {
					t.Fatalf("task %s status=%s runtime=%s originator=%s accountable=%s, want queued on %s by %s", run.id, task.Status, uuidToString(task.RuntimeID), uuidToString(task.OriginatorUserID), uuidToString(task.AccountableUserID), row.RuntimeID, user)
				}
				switch scenario {
				case "all offline":
					for range 2 {
						resp := decodeBatchClaim(t, postBatchClaim(t, testWorkspaceID, []string{f.primary.RuntimeID, f.backup.RuntimeID}, 1))
						if len(resp.Tasks) != 0 {
							t.Fatal("an offline runtime received a task")
						}
					}
					assertWaitNotices(t, run.id, user, 1)
					dbfx.Exec(t, "UPDATE agent_runtime SET status='online',last_seen_at=now() WHERE id=$1", f.backup.RuntimeID)
					row = f.backup
				case "offline at enqueue":
					f.recoverPrimary(t)
				case "offline before claim":
					dbfx.Exec(t, "UPDATE agent_runtime SET status='offline', last_seen_at=now()-interval '1 hour' WHERE id=$1", f.primary.RuntimeID)
					row = f.backup
				case "revoked before claim":
					dbfx.Exec(t, "DELETE FROM project_member WHERE project_id=$1 AND user_id=$2", project, user)
					resp := decodeBatchClaim(t, postBatchClaim(t, testWorkspaceID, []string{f.primary.RuntimeID, f.backup.RuntimeID}, 1))
					if len(resp.Tasks) != 0 || dbfx.Count(t, "SELECT count(*) FROM task_token WHERE task_id=$1", run.id) != 0 {
						t.Fatal("revoked project run received a delivery or token")
					}
					return
				}
				batch := scenario == "offline before claim"
				var got AgentTaskResponse
				if entry == "chat" {
					got = f.claim(t, run.nativeFallbackTask, row, batch, entryMessage)
					if got.PriorSessionID != "" || got.PriorWorkDir != "" {
						t.Fatal("new project chat inherited private session state")
					}
				} else {
					got = f.deliver(t, run.nativeFallbackTask, row, batch)
					if entry == "run_only" && (got.AutopilotID != run.autopilot || got.AutopilotRunID != run.run || got.AutopilotSource != "manual" || got.AutopilotDescription != entryMessage) {
						t.Fatal("claim lost the manual autopilot run or instructions")
					}
				}
				if got.InitiatorType != "member" || got.InitiatorID != user || got.AccountableUserID != user {
					t.Fatalf("claim initiator=%s/%s accountable=%s, want member %s", got.InitiatorType, got.InitiatorID, got.AccountableUserID, user)
				}
				if got.ProjectID != project || len(got.Repos) != 1 || got.Repos[0].URL != wantRepo {
					t.Fatalf("claim project=%q repo count=%d, want project=%q repo=%s", got.ProjectID, len(got.Repos), project, wantRepo)
				}
				if scenario == "all offline" {
					assertWaitNotices(t, run.id, user, 1)
				}
				if base != "" {
					dir := boardCheckout(t, got, base)()
					data, err := os.ReadFile(filepath.Join(dir, "work.txt"))
					if err != nil || string(data) != "shared base\n" {
						t.Fatalf("missing pinned content: %v", err)
					}
					t.Logf("%s backup read work.txt at %s", entry, base)
				}
				if scenario == "revoked before start" {
					dbfx.Exec(t, "DELETE FROM project_member WHERE project_id=$1 AND user_id=$2", project, user)
					req := newOwnerDaemonRequest(http.MethodPost, "/start", map[string]any{"runtime_id": got.RuntimeID, "dispatched_at": got.DispatchedAt})
					testutil.Call(t, testHandler.StartTask, withURLParam(req, "taskId", run.id)).Want(http.StatusConflict)
					if dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE id=$1 AND started_at IS NOT NULL", run.id) != 0 {
						t.Fatal("revoked project task started")
					}
				}
			})
		}
	}
}

func TestTeamProjectDeliveryBoundary(t *testing.T) {
	for _, entry := range []string{"chat", "run_only", "create_issue"} {
		for _, scenario := range []string{"legacy backup", "replace project", "detach project"} {
			if entry == "create_issue" && scenario != "legacy backup" {
				continue
			}
			t.Run(entry+"/"+scenario, func(t *testing.T) {
				f := newFallbackChat(t, true)
				f.capabilities = "task-scoped-repos-v1"
				project := dbfx.Project(t, "Original", testutil.Cols{"visibility": projectaccess.VisibilityPrivate})
				addProjectMemberRow(t, project, testUserID)
				addProjectMemberRow(t, project, uuidToString(f.member.UserID))
				dbfx.Insert(t, "project_resource", testutil.Cols{"project_id": project, "workspace_id": testWorkspaceID, "position": 0, "resource_type": "github_repo", "resource_ref": `{"url":"` + entryProjectRepo + `"}`})
				run := startProjectEntry(t, &f, entry, project, false)
				capabilities := ""
				if scenario != "legacy backup" {
					capabilities = "task-scoped-repos-v1"
					var next any
					if scenario == "replace project" {
						next = dbfx.Project(t, "Other")
					}
					if entry == "chat" {
						dbfx.Exec(t, "UPDATE chat_session SET project_id=$2 WHERE id=$1", f.session, next)
					} else {
						dbfx.Exec(t, "UPDATE autopilot SET project_id=$2 WHERE id=$1", run.autopilot, next)
					}
				}
				resp := decodeBatchClaim(t, postBatchClaimWithCapabilities(t, testWorkspaceID, []string{f.backup.RuntimeID}, 1, capabilities))
				if len(resp.Tasks) != 0 || dbfx.Count(t, "SELECT count(*) FROM task_token WHERE task_id=$1", run.id) != 0 {
					t.Fatal("unexpected project delivery or token")
				}
				if dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE id=$1 AND status='failed'", run.id) != 1 || dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE retry_of_task_id=$1", run.id) != 0 {
					t.Fatal("unsafe claim did not stop the original run")
				}
			})
		}
	}
}
