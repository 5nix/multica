package handler

import (
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/agent"
)

func startProjectQuickDispatch(t *testing.T, f fallbackChatFixture, project string) nativeFallbackTask {
	t.Helper()
	user := uuidToString(f.member.UserID)
	dbfx.Exec(t, "UPDATE agent_runtime SET metadata=jsonb_build_object('cli_version',$1::text) WHERE id IN ($2,$3)", agent.MinQuickCreateFieldsCLIVersion, f.primary.RuntimeID, f.backup.RuntimeID)
	dbfx.Cleanup(t, "DELETE FROM agent_task_queue WHERE agent_id=$1", f.agent)
	dbfx.Cleanup(t, "DELETE FROM inbox_item WHERE workspace_id=$1 AND recipient_id=$2 AND details->>'task_id' IN (SELECT id::text FROM agent_task_queue WHERE agent_id=$3)", testWorkspaceID, user, f.agent)
	req := newRequestAs(user, http.MethodPost, "/api/issues/quick-create", QuickCreateIssueRequest{AgentID: f.agent, ProjectID: project, Prompt: entryMessage, Priority: "high"})
	req = req.WithContext(middleware.SetMemberContext(req.Context(), testWorkspaceID, f.member))
	var out QuickCreateIssueResponse
	testutil.Call(t, testHandler.QuickCreateIssue, req).Want(http.StatusAccepted).JSON(&out)
	return nativeFallbackTask{id: out.TaskID}
}

func TestTeamProjectQuickDispatch(t *testing.T) {
	for _, scenario := range []string{"preflight quota", "old stop", "revoke", "already started"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFallbackChat(t, true)
			f.useTrae(t, &f.primary)
			f.recoverPrimary(t)
			user := uuidToString(f.member.UserID)
			project := dbfx.Project(t, "Quick dispatch", testutil.Cols{"visibility": projectaccess.VisibilityPrivate})
			addProjectMemberRow(t, project, testUserID)
			addProjectMemberRow(t, project, user)
			base := linkBoardRepository(t, project)
			first := startProjectQuickDispatch(t, f, project)
			got := claimProjectWork(t, f.primary.RuntimeID, true)
			if got == nil || got.ID != first.id || got.QuickCreatePrompt != entryMessage || got.ExecutionReleaseSupported || got.ProjectHandoff != nil {
				t.Fatal("expected a fresh quick-create claim without file replay")
			}
			if scenario == "already started" {
				report := startTraeDisconnect(t, *got, testUserID)
				req := newOwnerDaemonRequest(http.MethodPost, "/fail", report)
				testutil.Call(t, testHandler.FailTask, withURLParam(req, "taskId", got.ID)).Want(http.StatusOK)
				if dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE retry_of_task_id=$1", first.id) != 0 {
					t.Fatal("started quick-create must not be repeated")
				}
				return
			}
			reportAdvanceQuota(t, first, testUserID, nativeRelease(t, first))
			if dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE retry_of_task_id=$1 AND status='queued' AND runtime_id=$2 AND originator_user_id=$3", first.id, f.backup.RuntimeID, user) != 1 ||
				dbfx.Count(t, "SELECT count(*) FROM inbox_item WHERE details->>'task_id'=$1 AND type IN ('quick_create_failed','quick_create_unconfirmed')", first.id) != 0 ||
				dbfx.Count(t, "SELECT count(*) FROM task_token WHERE task_id=$1", first.id) != 0 {
				t.Fatal("expected one backup without an obsolete failure notice or token")
			}
			if scenario == "old stop" {
				req := newRequestAs(user, http.MethodPost, "/cancel", nil)
				req = req.WithContext(middleware.SetMemberContext(req.Context(), testWorkspaceID, f.member))
				var out CancelTaskByUserResponse
				testutil.Call(t, testHandler.CancelTaskByUser, withURLParam(req, "taskId", first.id)).Want(http.StatusOK).JSON(&out)
				if out.ID == first.id || out.Status != "cancelled" || dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE retry_of_task_id=$1 AND id=$2 AND status='cancelled'", first.id, out.ID) != 1 {
					t.Fatal("stop missed pending quick-create")
				}
				return
			}
			if scenario == "revoke" {
				dbfx.Exec(t, "DELETE FROM project_member WHERE project_id=$1 AND user_id=$2", project, user)
				if got := claimProjectWork(t, f.backup.RuntimeID, true); got != nil {
					t.Fatal("revoked task delivered")
				}
				return
			}
			next := claimProjectWork(t, f.backup.RuntimeID, true)
			if next == nil || next.ID == first.id || next.QuickCreatePrompt != entryMessage || next.QuickCreatePriority != "high" || next.ProjectID != project || len(next.Repos) != 1 || next.Repos[0].Ref != base || next.AccountableUserID != user || next.InitiatorID != user || next.PriorWorkDir != "" || next.PriorSessionID != "" {
				t.Fatal("lost quick-create input or member")
			}
			startGenerationTask(t, nativeFallbackTask{id: next.ID}, next.RuntimeID, *next.DispatchedAt)
		})
	}
}
