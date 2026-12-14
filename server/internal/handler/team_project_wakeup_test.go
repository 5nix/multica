package handler

import (
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/agent"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestTeamProjectQuickCreateAndWakeup(t *testing.T) {
	for _, entry := range []string{"quick_create", "issue_wakeup"} {
		for _, scenario := range []string{"primary", "workspace default", "all offline", "revoked before wait", "offline at request", "offline before claim", "not a member", "revoked before claim", "revoked before start", "single row revoked before claim", "single row revoked before start", "incompatible backup"} {
			if scenario == "incompatible backup" && entry != "quick_create" {
				continue
			}
			t.Run(entry+"/"+scenario, func(t *testing.T) {
				f := newFallbackChat(t, true)
				if strings.HasPrefix(scenario, "single row ") {
					dbfx.Exec(t, "UPDATE team_agent_fallback SET rows=rows-1, version=version+1 WHERE agent_id=$1", f.agent)
				}
				f.capabilities = "task-scoped-repos-v1"
				user := uuidToString(f.member.UserID)
				post := func(path string, body any) *http.Request {
					req := newRequestAs(user, http.MethodPost, path, body)
					return req.WithContext(middleware.SetMemberContext(req.Context(), testWorkspaceID, f.member))
				}
				dbfx.Exec(t, "UPDATE agent_runtime SET metadata=jsonb_build_object('cli_version',$1::text) WHERE id IN ($2,$3)", agent.MinQuickCreateFieldsCLIVersion, f.primary.RuntimeID, f.backup.RuntimeID)
				if scenario == "all offline" {
					waitBackupOffline(t, f.nativeFallbackFixture)
				} else if scenario != "offline at request" {
					f.recoverPrimary(t)
				}
				project := dbfx.Project(t, "Project review", testutil.Cols{"visibility": projectaccess.VisibilityPrivate})
				addProjectMemberRow(t, project, testUserID)
				if scenario != "not a member" {
					addProjectMemberRow(t, project, user)
				}
				setHandlerTestWorkspaceRepos(t, []map[string]string{{"url": entryWorkspaceRepo}})
				wantRepo := entryWorkspaceRepo
				if scenario != "workspace default" {
					wantRepo = entryProjectRepo
					dbfx.Insert(t, "project_resource", testutil.Cols{"project_id": project, "workspace_id": testWorkspaceID, "position": 0, "resource_type": "github_repo", "resource_ref": `{"url":"` + entryProjectRepo + `"}`})
				}
				dbfx.Cleanup(t, "DELETE FROM agent_task_queue WHERE agent_id=$1", f.agent)
				var task nativeFallbackTask
				var wakeup string
				if entry == "quick_create" {
					req := post("/api/issues/quick-create", QuickCreateIssueRequest{AgentID: f.agent, ProjectID: project, Prompt: entryMessage})
					result := testutil.Call(t, testHandler.QuickCreateIssue, req)
					switch scenario {
					case "not a member":
						result.Want(http.StatusBadRequest)
					default:
						var accepted QuickCreateIssueResponse
						result.Want(http.StatusAccepted).JSON(&accepted)
						task.id = accepted.TaskID
					}
				} else {
					task, wakeup = startTeamProjectWakeup(t, f, project, scenario == "not a member")
				}
				count := dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE agent_id=$1", f.agent)
				if scenario == "not a member" {
					if count != 0 {
						t.Fatalf("rejected request queued %d tasks", count)
					}
					return
				}
				if count != 1 || task.id == "" {
					t.Fatalf("expected one queued task, count=%d id=%q", count, task.id)
				}
				queued, err := testHandler.Queries.GetAgentTask(t.Context(), parseUUID(task.id))
				if err != nil {
					t.Fatal(err)
				}
				target := f.primary
				if scenario == "offline at request" {
					target = f.backup
				}
				if queued.Status != "queued" || queued.OriginatorUserID != f.member.UserID || queued.AccountableUserID != f.member.UserID || queued.ChatSessionID.Valid || uuidToString(queued.RuntimeID) != target.RuntimeID {
					t.Fatalf("unexpected task status=%s originator=%s accountable=%s chat=%s runtime=%s", queued.Status, uuidToString(queued.OriginatorUserID), uuidToString(queued.AccountableUserID), uuidToString(queued.ChatSessionID), uuidToString(queued.RuntimeID))
				}
				revoke := func() { dbfx.Exec(t, "DELETE FROM project_member WHERE project_id=$1 AND user_id=$2", project, user) }
				noDelivery := func(runtimes ...string) {
					t.Helper()
					resp := decodeBatchClaim(t, postBatchClaimWithCapabilities(t, testWorkspaceID, runtimes, 1, f.capabilities))
					if len(resp.Tasks) != 0 || dbfx.Count(t, "SELECT count(*) FROM task_token WHERE task_id=$1", task.id) != 0 {
						t.Fatal("unexpected delivery or task token")
					}
				}
				switch scenario {
				case "all offline", "revoked before wait":
					if scenario == "revoked before wait" {
						revoke()
						waitBackupOffline(t, f.nativeFallbackFixture)
						dbfx.Exec(t, "UPDATE agent_runtime SET status='offline',last_seen_at=now()-interval '1 hour' WHERE id=$1", f.primary.RuntimeID)
					}
					for range 2 {
						noDelivery(f.primary.RuntimeID, f.backup.RuntimeID)
					}
					if dbfx.Count(t, "SELECT count(*) FROM team_task_fallback WHERE task_id=$1 AND waiting", task.id) != 1 {
						t.Fatal("not waiting")
					}
					if scenario == "revoked before wait" {
						assertWaitNotices(t, task.id, user, 0)
						return
					}
					assertWaitNotices(t, task.id, user, 1)
					dbfx.Exec(t, "UPDATE agent_runtime SET status='online',last_seen_at=now() WHERE id=$1", f.backup.RuntimeID)
					target = f.backup
				case "incompatible backup":
					dbfx.Exec(t, "UPDATE agent_runtime SET status='offline',last_seen_at=now()-interval '1 hour' WHERE id=$1", f.primary.RuntimeID)
					dbfx.Exec(t, "UPDATE agent_runtime SET metadata='{}' WHERE id=$1", f.backup.RuntimeID)
					noDelivery(f.backup.RuntimeID)
					return
				case "revoked before claim", "single row revoked before claim":
					revoke()
					noDelivery(f.primary.RuntimeID, f.backup.RuntimeID)
					return
				case "offline before claim", "offline at request":
					if scenario == "offline before claim" {
						dbfx.Exec(t, "UPDATE agent_runtime SET status='offline',last_seen_at=now()-interval '1 hour' WHERE id=$1", f.primary.RuntimeID)
					}
					target = f.backup
				}
				got := f.deliver(t, task, target, true)
				if scenario == "all offline" {
					assertWaitNotices(t, task.id, user, 1)
				}
				if got.InitiatorType != "member" || got.InitiatorID != user || got.AccountableUserID != user {
					t.Fatalf("initiator=%s/%s accountable=%s, want member %s", got.InitiatorType, got.InitiatorID, got.AccountableUserID, user)
				}
				if got.ProjectID != project || len(got.Repos) != 1 || got.Repos[0].URL != wantRepo {
					t.Fatalf("project=%q repos=%d, want project=%q repo=%s", got.ProjectID, len(got.Repos), project, wantRepo)
				}
				if got.WakeupID != wakeup || (entry == "quick_create" && got.QuickCreatePrompt != entryMessage) || (entry == "issue_wakeup" && !strings.Contains(got.HandoffNote, entryMessage)) {
					t.Fatal("claim lost its entry instructions or rule identity")
				}
				if got.ChatSessionID != "" || got.ChatMessage != "" || got.PriorSessionID != "" || got.PriorWorkDir != "" {
					t.Fatal("project task inherited private chat context")
				}
				if got.DispatchedAt == nil || *got.DispatchedAt == "" {
					t.Fatal("claim has no dispatch timestamp")
				}
				if strings.HasSuffix(scenario, "revoked before start") {
					revoke()
					req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+task.id+"/start", map[string]string{"runtime_id": got.RuntimeID, "dispatched_at": *got.DispatchedAt})
					testutil.Call(t, testHandler.StartTask, withURLParam(req, "taskId", task.id)).Want(http.StatusConflict)
					if dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE id=$1 AND started_at IS NULL AND status='failed'", task.id) != 1 ||
						dbfx.Count(t, "SELECT count(*) FROM task_token WHERE task_id=$1", task.id) != 0 ||
						dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE retry_of_task_id=$1", task.id) != 0 {
						t.Fatal("revoked claim was not retired")
					}
					return
				}
				startGenerationTask(t, task, got.RuntimeID, *got.DispatchedAt)
				if scenario == "primary" {
					path := "/api/chat/sessions/" + f.session
					own := chatPendingCtxAs(t, newRequestAs(user, http.MethodGet, path, nil), user)
					testutil.Call(t, testHandler.GetChatSession, withURLParam(own, "sessionId", f.session)).Want(http.StatusOK)
					other := withChatTestWorkspaceCtx(t, newRequest(http.MethodGet, path, nil))
					testutil.Call(t, testHandler.GetChatSession, withURLParam(other, "sessionId", f.session)).Want(http.StatusForbidden)
				}
				if dbfx.Count(t, "SELECT count(*) FROM chat_session WHERE id=$1 AND creator_id=$2 AND project_id IS NULL AND session_id='primary-session' AND work_dir='/tmp/primary-chat'", f.session, user) != 1 {
					t.Fatal("project run changed the private conversation")
				}
			})
		}
	}
}

func startTeamProjectWakeup(t *testing.T, f fallbackChatFixture, project string, denied bool) (nativeFallbackTask, string) {
	t.Helper()
	user := uuidToString(f.member.UserID)
	issue := dbfx.Issue(t, "Review changes", testutil.Cols{"project_id": project})
	dbfx.Cleanup(t, "DELETE FROM issue_wakeup WHERE issue_id=$1", issue)
	dbfx.Cleanup(t, "DELETE FROM issue_wakeup_receipt WHERE wakeup_id IN (SELECT id FROM issue_wakeup WHERE issue_id=$1)", issue)
	path := "/api/issues/" + issue + "/wakeups"
	req := newRequestAs(user, http.MethodPost, path, map[string]any{"agent_id": f.agent, "kind": "every", "interval_seconds": 3600, "instruction": entryMessage})
	req = req.WithContext(middleware.SetMemberContext(req.Context(), testWorkspaceID, f.member))
	result := testutil.Call(t, testHandler.CreateIssueWakeup, withURLParam(req, "id", issue))

	if denied {
		result.Want(http.StatusNotFound)
		if dbfx.Count(t, "SELECT count(*) FROM issue_wakeup WHERE issue_id=$1", issue) != 0 {
			t.Fatal("nonmember registered a rule")
		}
		return nativeFallbackTask{}, ""
	}
	var rule db.IssueWakeup
	result.Want(http.StatusCreated).JSON(&rule)
	if rule.CreatedBy != f.member.UserID {
		t.Fatal("wrong rule owner")
	}
	wakeup := uuidToString(rule.ID)
	// A workspace owner can trigger another member's rule without becoming its execution identity.
	trigger := newRequestAs(testUserID, http.MethodPost, path+"/"+wakeup+"/trigger", nil)
	testutil.Call(t, testHandler.TriggerIssueWakeup, withURLParams(trigger, "id", issue, "wakeupID", wakeup)).Want(http.StatusNoContent)
	var taskID string
	dbfx.QueryRow(t, "SELECT last_task_id FROM issue_wakeup WHERE id=$1", wakeup).Scan(&taskID)
	return nativeFallbackTask{id: taskID, issue: issue}, wakeup
}

func TestTeamProjectWakeupHandoff(t *testing.T) {
	for _, scenario := range []string{"retry", "changed before start", "disabled before retry", "changed before resume", "check-in"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFallbackChat(t, true)
			f.useTrae(t, &f.primary)
			f.recoverPrimary(t)
			project := dbfx.Project(t, "Wakeup handoff", testutil.Cols{"visibility": projectaccess.VisibilityPrivate})
			addProjectMemberRow(t, project, testUserID)
			addProjectMemberRow(t, project, uuidToString(f.member.UserID))
			linkBoardRepository(t, project)
			first, rule := startTeamProjectWakeup(t, f, project, false)
			got := claimProjectWork(t, f.primary.RuntimeID, true)
			if got == nil || got.ID != first.id || got.WakeupID != rule || !got.ExecutionReleaseSupported || !got.ProjectHandoff.Valid() {
				t.Fatal("expected the original wakeup and its checkout grant")
			}
			rejectStart := func(got *AgentTaskResponse) {
				t.Helper()
				dbfx.Exec(t, "UPDATE issue_wakeup SET revision=revision+1,instruction='new goal' WHERE id=$1", rule)
				req := newOwnerDaemonRequest(http.MethodPost, "/start", map[string]any{"runtime_id": got.RuntimeID, "dispatched_at": *got.DispatchedAt, "capabilities": []string{"project-handoff-v2", "project-create-v1"}})
				testutil.Call(t, testHandler.StartTask, withURLParam(req, "taskId", got.ID)).Want(http.StatusConflict)
				if dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE id=$1 AND status='failed' AND started_at IS NULL", got.ID) != 1 || dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE retry_of_task_id=$1", got.ID) != 0 || dbfx.Count(t, "SELECT count(*) FROM team_task_fallback WHERE root_task_id=$1 AND project_handoff IS NOT NULL", first.id) != 0 {
					t.Fatal("stale wakeup was not retired")
				}
			}
			if scenario == "changed before start" {
				rejectStart(got)
				return
			}
			report := startTraeDisconnect(t, *got, testUserID)
			if scenario == "disabled before retry" {
				dbfx.Exec(t, "UPDATE issue_wakeup SET disabled_at=now(),enabled=false WHERE id=$1", rule)
			}
			if scenario == "check-in" {
				svc := service.IssueWakeupService{Tasks: testHandler.TaskService}
				if err := svc.CheckIn(t.Context(), parseUUID(first.issue), parseUUID(rule), parseUUID(got.ID), f.agent, "already reported"); err != nil {
					t.Fatal(err)
				}
			}
			work := got.ProjectHandoff
			work.Files = []protocol.ProjectEdit{{Path: "draft.md", Created: true, Content: []byte("review")}}
			report.ExecutionRelease.ProjectHandoff = work
			report.ExecutionRelease.ProjectEditDigest = work.Digest()
			req := newOwnerDaemonRequest(http.MethodPost, "/fail", report)
			testutil.Call(t, testHandler.FailTask, withURLParam(req, "taskId", got.ID)).Want(http.StatusOK)
			if scenario == "disabled before retry" || scenario == "check-in" {
				if dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE retry_of_task_id=$1", got.ID) != 0 {
					t.Fatal("retired or already reported wakeup scheduled again")
				}
				return
			}
			dbfx.Exec(t, "UPDATE agent_task_queue SET fire_at=now()-interval '1 second' WHERE retry_of_task_id=$1", got.ID)
			next := claimProjectWork(t, f.primary.RuntimeID, true)
			if next == nil || next.WakeupID != rule || next.IssueID != first.issue || next.HandoffNote != got.HandoffNote || next.ProjectHandoffDigest != work.Digest() {
				t.Fatal("lost wakeup rule, instructions or draft")
			}
			if scenario == "changed before resume" {
				rejectStart(next)
			}
		})
	}
}
