package handler

import (
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestTeamProjectChatHandoff(t *testing.T) {
	for _, scenario := range []string{"next turn", "cancel", "membership renewed", "project detached", "old worker", "issue worker", "no project", "no release", "replaced before start"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFallbackChat(t, true)
			f.useTrae(t, &f.primary)
			f.recoverPrimary(t)
			user := uuidToString(f.member.UserID)
			if scenario == "no project" {
				f.send(t, "personal turn", f.primary)
				got := claimProjectWork(t, f.primary.RuntimeID, true)
				if got == nil || got.ProjectHandoff != nil || got.ExecutionReleaseSupported {
					t.Fatal("personal turn acquired a project grant")
				}
				return
			}
			project := dbfx.Project(t, "Project discussion", testutil.Cols{"visibility": projectaccess.VisibilityPrivate})
			addProjectMemberRow(t, project, testUserID)
			addProjectMemberRow(t, project, user)
			linkBoardRepository(t, project)
			first := startProjectEntry(t, &f, "chat", project, false)
			got := claimProjectWork(t, f.primary.RuntimeID, scenario != "old worker")
			if got == nil || got.ID != first.id || got.ChatSessionID != f.session || got.ChatMessage != entryMessage || got.IssueID != "" || got.AccountableUserID != user {
				t.Fatal("missing original project turn")
			}
			if scenario == "old worker" {
				if got.ExecutionReleaseSupported || got.ProjectHandoff != nil {
					t.Fatal("legacy worker acquired a grant")
				}
				return
			}
			if !got.ExecutionReleaseSupported || !got.ProjectHandoff.Valid() {
				t.Fatal("fresh project chat missing checkout grant")
			}
			report := startTraeDisconnect(t, *got, testUserID)
			work := got.ProjectHandoff
			work.Files = []protocol.ProjectEdit{{Path: "draft.md", Created: true, Content: []byte("only this turn")}}
			report.ExecutionRelease.ProjectHandoff = work
			report.ExecutionRelease.ProjectEditDigest = work.Digest()
			if scenario == "no release" {
				report.ExecutionRelease = nil
			}
			if scenario == "project detached" {
				dbfx.Exec(t, "UPDATE chat_session SET project_id=NULL WHERE id=$1", f.session)
			}
			var later nativeFallbackTask
			if scenario == "next turn" || scenario == "cancel" || scenario == "issue worker" {
				later = f.send(t, "separate follow-up", f.primary)
			}
			for range 2 {
				req := newOwnerDaemonRequest(http.MethodPost, "/fail", report)
				testutil.Call(t, testHandler.FailTask, withURLParam(req, "taskId", got.ID)).Want(http.StatusOK)
			}
			if scenario == "no release" || scenario == "project detached" {
				if dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE retry_of_task_id=$1", first.id) != 0 {
					t.Fatal("unconfirmed turn retried")
				}
				return
			}
			var child string
			dbfx.QueryRow(t, `SELECT id FROM agent_task_queue WHERE retry_of_task_id=$1 AND chat_session_id=$2 AND chat_input_task_id=$1 AND initiator_user_id=$3 AND force_fresh_session AND status='deferred'`, first.id, f.session, user).Scan(&child)
			dbfx.Exec(t, "UPDATE agent_task_queue SET fire_at=now()+interval '1 minute' WHERE id=$1", child)
			if next := claimProjectWork(t, f.primary.RuntimeID, true); next != nil {
				t.Fatal("a new turn overtook the pending edits")
			}
			if scenario == "cancel" {
				req := f.messageRequest(map[string]string{})
				var cancelled CancelTaskByUserResponse
				testutil.Call(t, testHandler.CancelTaskByUser, withURLParam(req, "taskId", first.id)).Want(http.StatusOK).JSON(&cancelled)
				if cancelled.ID != child || cancelled.Status != "cancelled" {
					t.Fatalf("stopped %s instead of the retry", cancelled.ID)
				}
				next := claimProjectWork(t, f.primary.RuntimeID, true)
				if next == nil || next.ID != later.id || next.ProjectHandoffDigest != "" || next.PriorWorkDir != "" || next.PriorSessionID != "" {
					t.Fatal("independent turn inherited the stopped attempt")
				}
				return
			}
			if scenario == "membership renewed" {
				dbfx.Exec(t, "DELETE FROM project_member WHERE user_id=$1 AND project_id=$2", user, project)
				addProjectMemberRow(t, project, user)
			}
			dbfx.Exec(t, "UPDATE agent_task_queue SET fire_at=now()-interval '1 second' WHERE id=$1", child)
			runtime := f.primary.RuntimeID
			if scenario == "issue worker" {
				req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/runtimes/"+runtime+"/tasks/claim", nil)
				req.Header.Set("X-Client-Capabilities", "project-handoff-v2,task-scoped-repos-v1,project-create-v1,project-branch-v1,project-sparse-v1,project-multi-v1,project-directories-v1")
				var out struct {
					Task *AgentTaskResponse `json:"task"`
				}
				testutil.Call(t, testHandler.ClaimTaskByRuntime, withURLParam(req, "runtimeId", runtime)).Want(http.StatusOK).JSON(&out)
				if out.Task != nil || dbfx.Count(t, "SELECT count(*) FROM task_token WHERE task_id=$1", child) != 0 {
					t.Fatal("worker without chat support received the draft")
				}
				runtime = f.backup.RuntimeID
				if claimProjectWork(t, f.primary.RuntimeID, true) != nil {
					t.Fatal("later turn started before the backup")
				}
			}
			next := claimProjectWork(t, runtime, true)
			if scenario == "membership renewed" {
				if next != nil || dbfx.Count(t, "SELECT count(*) FROM task_token WHERE task_id=$1", child) != 0 {
					t.Fatal("rejoining restored a withdrawn grant")
				}
				return
			}
			if next == nil || next.ID != child || next.ChatSessionID != f.session || next.AccountableUserID != user || next.ChatMessage != entryMessage || next.ProjectHandoffDigest != work.Digest() || next.ProjectHandoff == nil || len(next.ProjectHandoff.Files) != 0 || next.PriorSessionID != "" || next.PriorWorkDir != "" {
				t.Fatal("wrong turn, resume state or edits in claim")
			}
			startRequest := func(caps ...string) *http.Request {
				req := newOwnerDaemonRequest(http.MethodPost, "/start", map[string]any{
					"runtime_id": next.RuntimeID, "dispatched_at": *next.DispatchedAt, "capabilities": caps,
				})
				return withURLParam(req, "taskId", child)
			}
			testutil.Call(t, testHandler.StartTask, startRequest(protocol.DaemonCapabilityProjectHandoffV2)).Want(http.StatusConflict)
			start := startRequest(protocol.DaemonCapabilityProjectHandoffV2, protocol.DaemonCapabilityProjectChatV1)
			if scenario == "replaced before start" {
				dbfx.Exec(t, "UPDATE project_resource SET id=gen_random_uuid() WHERE project_id=$1", project)
				testutil.Call(t, testHandler.StartTask, start).Want(http.StatusConflict)
				return
			}
			var receipt AgentTaskResponse
			testutil.Call(t, testHandler.StartTask, start).Want(http.StatusOK).JSON(&receipt)
			if receipt.ProjectHandoff.Digest() != work.Digest() || dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE chat_session_id=$1", f.session) != 3 {
				t.Fatal("retry lost edits or consumed new input")
			}
			assertTaskInputOwner(t, t.Context(), later.id, later.id)
		})
	}
}
