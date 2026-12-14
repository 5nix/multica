package handler

import (
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func changeProjectChatBinding(t *testing.T, f fallbackChatFixture, project any) {
	t.Helper()
	req := newRequestAs(uuidToString(f.member.UserID), http.MethodPatch, "/api/chat/sessions/"+f.session, map[string]any{"project_id": project})
	req = req.WithContext(middleware.SetMemberContext(req.Context(), testWorkspaceID, f.member))
	testutil.Call(t, testHandler.UpdateChatSession, withURLParam(req, "sessionId", f.session)).Want(http.StatusOK)
}

func setProjectChatAccess(t *testing.T, f fallbackChatFixture, allow bool) {
	t.Helper()
	body := map[string]any{"permission_mode": "private"}
	if allow {
		body = map[string]any{"permission_mode": "public_to", "invocation_targets": []map[string]string{{"target_type": "member", "target_id": uuidToString(f.member.UserID)}}}
	}
	req := newRequest(http.MethodPut, "/api/agents/"+f.agent, body)
	testutil.Call(t, testHandler.UpdateAgent, withURLParam(req, "id", f.agent)).Want(http.StatusOK)
}

func TestTeamProjectChatResume(t *testing.T) {
	for _, scenario := range []string{"unchanged", "profile command", "profile args", "profile rename", "native profile command", "native profile rename", "rename", "detached", "replacement", "relinked", "removed", "ref changed", "member rejoined", "owner rejoined", "legacy pointer", "personal attached", "single row", "native unchanged", "native detached", "native removed", "other runtime", "regranted", "native regranted", "retained", "native retained", "during turn", "native during turn"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFallbackChat(t, !strings.HasPrefix(scenario, "native "))
			f.recoverPrimary(t)
			var profile string
			if strings.Contains(scenario, "profile ") {
				profile = boardTurnProfile(t, f.primary.RuntimeID, "codex")
			}
			user := uuidToString(f.member.UserID)
			project := dbfx.Project(t, "Original project", testutil.Cols{"visibility": projectaccess.VisibilityPrivate})
			addProjectMemberRow(t, project, testUserID)
			addProjectMemberRow(t, project, user)
			linkBoardRepository(t, project)
			if scenario == "legacy pointer" {
				changeProjectChatBinding(t, f, project)
			} else {
				var first nativeFallbackTask
				if scenario == "personal attached" {
					first = f.send(t, entryMessage, f.primary)
				} else {
					first = startProjectEntry(t, &f, "chat", project, false).nativeFallbackTask
				}
				got := claimProjectWork(t, f.primary.RuntimeID, true)
				if got == nil || got.ID != first.id {
					t.Fatal("missing first turn")
				}
				startGenerationTask(t, first, got.RuntimeID, *got.DispatchedAt)
				if strings.HasSuffix(scenario, "during turn") {
					setProjectChatAccess(t, f, false)
					setProjectChatAccess(t, f, true)
				}
				if _, err := testHandler.TaskService.CompleteTask(t.Context(), parseUUID(first.id), completeResult(t, "original reply"), "first-session", "/tmp/first-work", "", false, "", ""); err != nil {
					t.Fatal(err)
				}
			}
			if profile != "" {
				updateTurnProfile(t, profile, strings.TrimPrefix(scenario, "native "))
			}
			expected := project
			switch scenario {
			case "regranted", "native regranted":
				setProjectChatAccess(t, f, false)
				setProjectChatAccess(t, f, true)
			case "retained", "native retained":
				setProjectChatAccess(t, f, true)
			case "rename":
				dbfx.Exec(t, "UPDATE project SET title='New title' WHERE id=$1", project)
			case "detached", "native detached":
				changeProjectChatBinding(t, f, nil)
				expected = ""
			case "replacement", "single row":
				expected = dbfx.Project(t, "New project")
				changeProjectChatBinding(t, f, expected)
				if scenario == "single row" {
					dbfx.Exec(t, "UPDATE team_agent_fallback SET rows=rows-1,version=version+1 WHERE agent_id=$1", f.agent)
				}
			case "personal attached":
				changeProjectChatBinding(t, f, project)
			case "relinked":
				changeProjectChatBinding(t, f, nil)
				changeProjectChatBinding(t, f, project)
			case "removed", "native removed":
				dbfx.Exec(t, "DELETE FROM project_resource WHERE project_id=$1", project)
			case "ref changed":
				dbfx.Exec(t, "UPDATE project_resource SET resource_ref=resource_ref || '{\"ref\":\"main\"}'::jsonb WHERE project_id=$1", project)
			case "member rejoined", "owner rejoined":
				id := user
				if scenario == "owner rejoined" {
					id = testUserID
				}
				dbfx.Exec(t, "DELETE FROM project_member WHERE project_id=$1 AND user_id=$2", project, id)
				addProjectMemberRow(t, project, id)
			}
			row := f.primary
			if scenario == "other runtime" {
				dbfx.Exec(t, "UPDATE agent_runtime SET status='offline', last_seen_at=now()-interval '1 hour' WHERE id=$1", f.primary.RuntimeID)
				row = f.backup
			}
			next := f.send(t, "continue the review", row)
			got := claimProjectWork(t, row.RuntimeID, true)
			if got == nil || got.ID != next.id || got.ProjectID != expected || got.ChatSkillMessage == nil || *got.ChatSkillMessage != "continue the review" {
				t.Fatal("lost current turn or project")
			}
			switch scenario {
			case "other runtime":
				if !strings.HasPrefix(got.ChatMessage, "Verify the current checkout") || !strings.HasSuffix(got.ChatMessage, "continue the review") {
					t.Fatal("cold project turn did not separate checkout guidance from current input")
				}
			case "detached", "removed", "legacy pointer":
				if strings.Contains(got.ChatMessage, "Verify the current checkout") {
					t.Fatal("unexpected checkout guidance without a repository or prior messages")
				}
			}
			if strings.HasSuffix(scenario, "profile rename") || scenario == "unchanged" || scenario == "native unchanged" || scenario == "rename" || strings.HasSuffix(scenario, "retained") {
				if got.PriorSessionID != "first-session" || got.PriorWorkDir != "/tmp/first-work" || got.ChatMessage != "continue the review" {
					t.Fatal("unchanged checkout lost its session")
				}
			} else {
				if got.PriorSessionID != "" || got.PriorWorkDir != "" {
					t.Fatal("resumed previous checkout after the project scope changed")
				}
				if scenario != "legacy pointer" && scenario != "single row" && scenario != "native detached" && scenario != "native removed" && (!strings.Contains(got.ChatMessage, "original reply") || strings.Count(got.ChatMessage, "continue the review") != 1) {
					t.Fatal("lost visible history or repeated the new input")
				}
			}
		})
	}
}

func TestTeamProjectChatInvocation(t *testing.T) {
	for _, scenario := range []string{"queued", "before delivery", "delivered", "busy history"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFallbackChat(t, false)
			f.recoverPrimary(t)
			project := dbfx.Project(t, "Project session")
			linkBoardRepository(t, project)
			first := startProjectEntry(t, &f, "chat", project, false)
			claim := func() *AgentTaskResponse { return claimProjectWork(t, f.primary.RuntimeID, true) }
			if scenario == "before delivery" {
				// The delivery gate must reject a stale response even if the
				// member already has a new grant when the agent lock is taken.
				task, err := testHandler.TaskService.ClaimTaskForRuntime(t.Context(), parseUUID(f.primary.RuntimeID))
				if err != nil || task == nil || uuidToString(task.ID) != first.id {
					t.Fatalf("claim task: %v", err)
				}
				runtime, err := testHandler.Queries.GetAgentRuntime(t.Context(), task.RuntimeID)
				if err != nil {
					t.Fatal(err)
				}
				req := newOwnerDaemonRequest(http.MethodPost, "/claim", nil)
				response, _, _, _, _, failure := testHandler.buildClaimedTaskResponse(req, task, runtime, f.primary.RuntimeID, testWorkspaceID)
				if failure != nil || response.chatCheckout == "" {
					t.Fatal("missing project checkout before delivery")
				}
				setProjectChatAccess(t, f, false)
				setProjectChatAccess(t, f, true)
				_, failure, err = testHandler.finalizeClaimDelivery(t.Context(), task, runtime, f.primary.RuntimeID, testWorkspaceID, &response, db.CreateTaskTokenParams{}, nil, false, nil)
				if err != nil || failure == nil || !failure.settled || failure.status != http.StatusConflict || taskStatus(t, first.id) != "failed" ||
					dbfx.Count(t, "SELECT count(*) FROM task_token WHERE task_id=$1", first.id) != 0 {
					t.Fatalf("stale delivery did not settle cleanly: %+v, %v", failure, err)
				}
				return
			}
			if scenario == "queued" {
				setProjectChatAccess(t, f, false)
				setProjectChatAccess(t, f, true)
				if claim() != nil || taskStatus(t, first.id) != "failed" {
					t.Fatal("queued chat survived a withdrawn grant")
				}
				return
			}
			got := claim()
			if got == nil || got.ID != first.id || got.DispatchedAt == nil {
				t.Fatal("missing first delivery")
			}
			if scenario == "delivered" {
				setProjectChatAccess(t, f, false)
				setProjectChatAccess(t, f, true)
				req := newOwnerDaemonRequest(http.MethodPost, "/start", map[string]any{"runtime_id": got.RuntimeID, "dispatched_at": got.DispatchedAt})
				testutil.Call(t, testHandler.StartTask, withURLParam(req, "taskId", first.id)).Want(http.StatusConflict)
				if taskStatus(t, first.id) != "failed" {
					t.Fatal("retired chat still pending")
				}
				return
			}
			startGenerationTask(t, first.nativeFallbackTask, got.RuntimeID, *got.DispatchedAt)
			if _, err := testHandler.TaskService.CompleteTask(t.Context(), parseUUID(first.id), completeResult(t, "done"), "old-session", "/tmp/old-work", "", false, "", ""); err != nil {
				t.Fatal(err)
			}
			tx, err := testPool.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(t.Context())
			if _, err := tx.Exec(t.Context(), "SELECT id FROM agent_task_queue WHERE id=$1 FOR UPDATE", first.id); err != nil {
				t.Fatal(err)
			}
			req := newRequest(http.MethodPut, "/api/agents/"+f.agent, map[string]any{"permission_mode": "private"})
			testutil.Call(t, testHandler.UpdateAgent, withURLParam(req, "id", f.agent)).Want(http.StatusConflict)
			if err := tx.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			next := f.send(t, "continue after rollback", f.primary)
			if resumed := claim(); resumed == nil || resumed.ID != next.id || resumed.PriorSessionID != "old-session" || resumed.PriorWorkDir != "/tmp/old-work" {
				t.Fatal("failed permission update partially retired chat access")
			}
		})
	}
}
