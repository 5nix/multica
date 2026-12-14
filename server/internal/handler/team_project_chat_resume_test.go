package handler

import (
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func changeProjectChatBinding(t *testing.T, f fallbackChatFixture, project any) {
	t.Helper()
	req := newRequestAs(uuidToString(f.member.UserID), http.MethodPatch, "/api/chat/sessions/"+f.session, map[string]any{"project_id": project})
	req = req.WithContext(middleware.SetMemberContext(req.Context(), testWorkspaceID, f.member))
	testutil.Call(t, testHandler.UpdateChatSession, withURLParam(req, "sessionId", f.session)).Want(http.StatusOK)
}

func TestTeamProjectChatResume(t *testing.T) {
	for _, scenario := range []string{"unchanged", "rename", "detached", "replacement", "relinked", "removed", "ref changed", "member rejoined", "owner rejoined", "legacy pointer", "personal attached", "single row", "native unchanged", "native detached", "native removed", "other runtime"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFallbackChat(t, !strings.HasPrefix(scenario, "native "))
			f.recoverPrimary(t)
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
				if _, err := testHandler.TaskService.CompleteTask(t.Context(), parseUUID(first.id), completeResult(t, "original reply"), "first-session", "/tmp/first-work", "", false, "", ""); err != nil {
					t.Fatal(err)
				}
			}
			expected := project
			switch scenario {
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
			if scenario == "unchanged" || scenario == "native unchanged" || scenario == "rename" {
				if got.PriorSessionID != "first-session" || got.PriorWorkDir != "/tmp/first-work" || got.ChatMessage != "continue the review" {
					t.Fatal("unchanged checkout lost its session")
				}
			} else {
				if got.PriorSessionID != "" || got.PriorWorkDir != "" {
					t.Fatal("resumed previous checkout after the project scope changed")
				}
				if scenario != "legacy pointer" && scenario != "single row" && !strings.HasPrefix(scenario, "native ") && (!strings.Contains(got.ChatMessage, "original reply") || strings.Count(got.ChatMessage, "continue the review") != 1) {
					t.Fatal("lost visible history or repeated the new input")
				}
			}
		})
	}
}
