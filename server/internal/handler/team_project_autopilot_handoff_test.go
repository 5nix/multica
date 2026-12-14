package handler

import (
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestTeamProjectRunHandoff(t *testing.T) {
	for _, scenario := range []string{"retry", "preflight quota", "stop", "retired run", "instructions changed", "revoked", "unconfirmed release", "old worker"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFallbackChat(t, true)
			f.useTrae(t, &f.primary)
			f.recoverPrimary(t)
			user := uuidToString(f.member.UserID)
			project := dbfx.Project(t, "Project automation", testutil.Cols{"visibility": projectaccess.VisibilityPrivate})
			addProjectMemberRow(t, project, testUserID)
			addProjectMemberRow(t, project, user)
			linkBoardRepository(t, project)
			first := startProjectEntry(t, &f, "run_only", project, false)
			got := claimProjectWork(t, f.primary.RuntimeID, scenario != "old worker")
			if got == nil || got.ID != first.id || got.AutopilotRunID != first.run || got.ProjectID != project || got.AccountableUserID != user || got.AutopilotDescription != entryMessage {
				t.Fatal("missing original automation")
			}
			if scenario == "old worker" {
				if got.ExecutionReleaseSupported || got.ProjectHandoff != nil {
					t.Fatal("legacy worker acquired a grant")
				}
				return
			}
			if !got.ExecutionReleaseSupported || !got.ProjectHandoff.Valid() {
				t.Fatal("missing automation checkout grant")
			}
			if scenario == "preflight quota" {
				reportAdvanceQuota(t, first.nativeFallbackTask, testUserID, nativeRelease(t, first.nativeFallbackTask))
				next := claimProjectWork(t, f.backup.RuntimeID, true)
				if next == nil || next.ID == first.id || next.AutopilotRunID != first.run || next.ProjectID != project ||
					next.AutopilotDescription != entryMessage || next.ProjectHandoffDigest != "" ||
					dbfx.Count(t, "SELECT count(*) FROM autopilot_run WHERE id=$1 AND task_id=$2 AND status='running'", first.run, next.ID) != 1 ||
					dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE retry_of_task_id=$1", first.id) != 1 {
					t.Fatal("prelaunch move lost or duplicated the run")
				}
				return
			}
			report := startTraeDisconnect(t, *got, testUserID)
			work := got.ProjectHandoff
			work.Files = []protocol.ProjectEdit{{Path: "report.md", Created: true, Content: []byte("review")}}
			report.ExecutionRelease.ProjectHandoff = work
			report.ExecutionRelease.ProjectEditDigest = work.Digest()
			switch scenario {
			case "retired run":
				dbfx.Exec(t, "UPDATE autopilot_run SET status='failed',completed_at=now() WHERE id=$1", first.run)
			case "instructions changed":
				dbfx.Exec(t, "UPDATE autopilot SET description='different job' WHERE id=$1", first.autopilot)
			case "unconfirmed release":
				report.ExecutionRelease = nil
			}
			for range 2 {
				req := newOwnerDaemonRequest(http.MethodPost, "/fail", report)
				testutil.Call(t, testHandler.FailTask, withURLParam(req, "taskId", got.ID)).Want(http.StatusOK)
			}
			syncTask := func(id string) {
				t.Helper()
				task, err := testHandler.Queries.GetAgentTask(t.Context(), parseUUID(id))
				if err != nil {
					t.Fatal(err)
				}
				testHandler.AutopilotService.SyncRunFromTask(t.Context(), task)
			}
			syncTask(got.ID)
			if scenario == "retired run" || scenario == "unconfirmed release" || scenario == "instructions changed" {
				if dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE retry_of_task_id=$1", got.ID) != 0 || dbfx.Count(t, "SELECT count(*) FROM autopilot_run WHERE id=$1 AND status='failed' AND task_id=$2", first.run, got.ID) != 1 {
					t.Fatal("unexpected new attempt")
				}
				return
			}
			var child string
			dbfx.QueryRow(t, `SELECT q.id FROM agent_task_queue q JOIN autopilot_run r ON r.id=q.autopilot_run_id
				WHERE q.retry_of_task_id=$1 AND r.id=$2 AND r.task_id=q.id AND r.status='running' AND q.status='deferred' AND q.accountable_user_id=$3`, got.ID, first.run, user).Scan(&child)
			if scenario == "stop" {
				req := newRequest(http.MethodPost, "/cancel", nil)
				var out CancelTaskByUserResponse
				testutil.Call(t, testHandler.CancelTaskByUser, withChatTestWorkspaceCtx(t, withURLParam(req, "taskId", got.ID))).Want(http.StatusOK).JSON(&out)
				if out.ID != child || out.Status != "cancelled" {
					t.Fatal("old stop missed the retry")
				}
				syncTask(child)
				if dbfx.Count(t, "SELECT count(*) FROM autopilot_run WHERE id=$1 AND status='failed' AND task_id=$2", first.run, child) != 1 {
					t.Fatal("stopped automation still running")
				}
				return
			}
			dbfx.Exec(t, "UPDATE agent_task_queue SET fire_at=now()-interval '1 second' WHERE id=$1", child)
			next := claimProjectWork(t, f.primary.RuntimeID, true)
			if next == nil || next.ID != child || next.AutopilotRunID != first.run || next.AutopilotDescription != entryMessage || next.ProjectHandoffDigest != work.Digest() || next.ProjectHandoff == nil || len(next.ProjectHandoff.Files) != 0 {
				t.Fatal("lost input or disclosed work before launch")
			}
			start := func(caps []string, status int) {
				t.Helper()
				req := newOwnerDaemonRequest(http.MethodPost, "/start", map[string]any{"runtime_id": next.RuntimeID, "dispatched_at": *next.DispatchedAt, "capabilities": caps})
				res := testutil.Call(t, testHandler.StartTask, withURLParam(req, "taskId", next.ID)).Want(status)
				if status == http.StatusOK {
					var receipt AgentTaskResponse
					res.JSON(&receipt)
					if receipt.ProjectHandoff.Digest() != work.Digest() {
						t.Fatal("pending work lost at launch")
					}
				}
			}
			start([]string{"project-handoff-v2"}, http.StatusConflict)
			want := http.StatusOK
			if scenario == "revoked" {
				dbfx.Exec(t, "DELETE FROM project_member WHERE user_id=$1 AND project_id=$2", user, project)
				want = http.StatusConflict
			}
			start([]string{"project-handoff-v2", "project-autopilot-v1"}, want)
		})
	}
}
