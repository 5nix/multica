package handler

import (
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestTeamProjectHandoffCancel(t *testing.T) {
	for _, tc := range []struct {
		name    string
		surface string
		target  string
	}{
		{"issue stops deferred retry", "issue", "waiting"},
		{"issue stops backup by first ID", "issue", "first"},
		{"activity stops backup by intermediate ID", "activity", "middle"},
		{"issue stops backup directly", "issue", "current"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, project, _, issue, _ := newProjectWork(t)
			cancel := func(id string) AgentTaskResponse {
				t.Helper()
				var out AgentTaskResponse
				if tc.surface == "activity" {
					req := newRequest(http.MethodPost, "/api/tasks/"+id+"/cancel", nil)
					testutil.Call(t, testHandler.CancelTaskByUser, withChatTestWorkspaceCtx(t, withURLParam(req, "taskId", id))).Want(http.StatusOK).JSON(&out)
				} else {
					req := newRequest(http.MethodPost, "/api/issues/"+issue+"/tasks/"+id+"/cancel", nil)
					testutil.Call(t, testHandler.CancelTask, withURLParams(req, "id", issue, "taskId", id)).Want(http.StatusOK).JSON(&out)
				}
				return out
			}
			var failed []string
			var current string
			var report protocol.TaskFailRequest
			for attempt := 0; attempt < 3; attempt++ {
				claim := claimProjectWork(t, f.primary.RuntimeID, true)
				if claim == nil || claim.IssueID != issue || claim.DispatchedAt == nil || !claim.ProjectHandoff.Valid() || !claim.ProjectCreateSupported || (attempt > 0 && claim.ID != current) {
					t.Fatalf("missing primary project attempt %d", attempt)
				}
				failed = append(failed, claim.ID)
				report = startTraeDisconnect(t, *claim, testUserID)
				if attempt == 2 || tc.target == "waiting" {
					claim.ProjectHandoff.Files = []protocol.ProjectEdit{{Path: "draft.txt", Created: true, Content: []byte("unfinished")}}
				}
				report.ExecutionRelease.ProjectHandoff = claim.ProjectHandoff
				report.ExecutionRelease.ProjectEditDigest = claim.ProjectHandoff.Digest()
				req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+claim.ID+"/fail", report)
				testutil.Call(t, testHandler.FailTask, withURLParam(req, "taskId", claim.ID)).Want(http.StatusOK)
				dbfx.QueryRow(t, "SELECT id FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2 AND retry_of_task_id=$3", issue, f.agent, claim.ID).Scan(&current)
				if tc.target == "waiting" {
					if taskStatus(t, current) != "deferred" {
						t.Fatal("retry was not waiting")
					}
					break
				}
				dbfx.Exec(t, "UPDATE agent_task_queue SET fire_at=now()-interval '1 second' WHERE id=$1 AND status='deferred'", current)
			}
			var backup *AgentTaskResponse
			if tc.target != "waiting" {
				backup = claimProjectWork(t, f.backup.RuntimeID, true)
				if backup == nil || backup.ID != current || backup.DispatchedAt == nil || backup.ProjectHandoffDigest == "" {
					t.Fatal("backup did not claim the successor")
				}
				req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+current+"/start", map[string]any{"runtime_id": backup.RuntimeID, "dispatched_at": *backup.DispatchedAt, "capabilities": []string{protocol.DaemonCapabilityProjectHandoffV2}})
				var started AgentTaskResponse
				testutil.Call(t, testHandler.StartTask, withURLParam(req, "taskId", current)).Want(http.StatusOK).JSON(&started)
				if started.Status != "running" || !started.ProjectHandoff.Valid() || started.ProjectHandoff.Digest() != report.ExecutionRelease.ProjectEditDigest || len(started.ProjectHandoff.Files) != 1 || string(started.ProjectHandoff.Files[0].Content) != "unfinished" {
					t.Fatal("backup started without the pending draft")
				}
			}
			target := failed[0]
			switch tc.target {
			case "middle":
				target = failed[1]
			case "current":
				target = current
			}
			stopped := cancel(target)
			if status := taskStatus(t, current); status != "cancelled" || stopped.ID != current || stopped.Status != "cancelled" || stopped.CancelledBy == nil || stopped.CancelledBy.ID != testUserID {
				t.Fatalf("stop %s returned %s (%s), successor %s is %s", target, stopped.ID, stopped.Status, current, status)
			}
			for _, id := range failed {
				if taskStatus(t, id) != "failed" {
					t.Fatalf("stop rewrote failed attempt %s", id)
				}
			}
			req := newRequest(http.MethodPost, "/api/tasks/"+current+"/rerun", nil)
			var next AgentTaskResponse
			testutil.Call(t, testHandler.RerunTaskByUser, withChatTestWorkspaceCtx(t, withURLParam(req, "taskId", current))).Want(http.StatusAccepted).JSON(&next)
			cancel(failed[0])
			fresh := claimProjectWork(t, f.primary.RuntimeID, true)
			if fresh == nil || fresh.DispatchedAt == nil || fresh.ID != next.ID || fresh.ID == current || fresh.ProjectID != project || fresh.IssueID != issue || fresh.ProjectHandoffDigest != "" || (fresh.ProjectHandoff != nil && len(fresh.ProjectHandoff.Files) != 0) {
				t.Fatal("old stop affected the independent primary rerun or leaked the draft")
			}
			startGenerationTask(t, nativeFallbackTask{issue: issue, id: fresh.ID}, fresh.RuntimeID, *fresh.DispatchedAt)
			cancel(current)
			last := failed[len(failed)-1]
			late := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+last+"/fail", report)
			testutil.Call(t, testHandler.FailTask, withURLParam(late, "taskId", last)).Want(http.StatusOK)
			complete := func(claim *AgentTaskResponse) {
				t.Helper()
				req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+claim.ID+"/complete", map[string]string{
					"runtime_id": claim.RuntimeID, "dispatched_at": *claim.DispatchedAt, "output": "done",
				})
				testutil.Call(t, testHandler.CompleteTask, withURLParam(req, "taskId", claim.ID)).Want(http.StatusOK)
			}
			if backup != nil {
				complete(backup)
			}
			if taskStatus(t, current) != "cancelled" || taskStatus(t, next.ID) != "running" || taskCountFor(t, issue, f.agent) != len(failed)+2 {
				t.Fatal("late callback or duplicate stop changed the independent run or revived its predecessor")
			}
			complete(fresh)
			cancel(fresh.ID)
			var total, matched int
			dbfx.QueryRow(t, `SELECT count(*), count(*) FILTER (
				WHERE details->>'task_id'=$2 AND details->>'agent_id'=$3
				  AND actor_type='member' AND actor_id=$4)
				FROM activity_log WHERE issue_id=$1 AND workspace_id=$5 AND action='task_cancelled'`,
				issue, current, f.agent, testUserID, testWorkspaceID).Scan(&total, &matched)
			if total != 1 || matched != 1 {
				t.Fatalf("cancellation activities: %d total, %d for the stopped successor; want one of each", total, matched)
			}
			if taskStatus(t, next.ID) != "completed" {
				t.Fatal("the independent rerun could not finish")
			}
		})
	}
}

func TestTeamPreflightCancel(t *testing.T) {
	stop := func(t *testing.T, r *http.Request, previous, current string) {
		t.Helper()
		var result CancelTaskByUserResponse
		testutil.Call(t, testHandler.CancelTaskByUser, withURLParam(r, "taskId", previous)).Want(http.StatusOK).JSON(&result)
		if result.ID != current || result.Status != "cancelled" || taskStatus(t, current) != "cancelled" || taskStatus(t, previous) != "failed" {
			t.Fatal("cancelling the failed attempt did not stop its successor")
		}
	}
	t.Run("chat", func(t *testing.T) {
		f := newFallbackChat(t, true)
		f.recoverPrimary(t)
		first := f.send(t, "original", f.primary)
		f.claim(t, first, f.primary, false, "original")
		release := nativeRelease(t, first)
		later := f.send(t, "new turn", f.primary)
		reportAdvanceQuota(t, first, testUserID, release)
		var current string
		dbfx.QueryRow(t, "SELECT id FROM agent_task_queue WHERE retry_of_task_id=$1", first.id).Scan(&current)
		path := "/api/tasks/" + first.id + "/cancel"
		other := withChatTestWorkspaceCtx(t, newRequest(http.MethodPost, path, nil))
		testutil.Call(t, testHandler.CancelTaskByUser, withURLParam(other, "taskId", first.id)).Want(http.StatusForbidden)
		req := newRequestAs(uuidToString(f.member.UserID), http.MethodPost, path, nil)
		stop(t, req.WithContext(middleware.SetMemberContext(req.Context(), testWorkspaceID, f.member)), first.id, current)
		f.claim(t, later, f.backup, false, "new turn")
	})
	t.Run("discussion", func(t *testing.T) {
		f := newFallbackDoc(t, true)
		f.recoverPrimary(t)
		root := f.post(t, testUserID, "", "Review once")
		id := f.queued(t, 1, root.ID, root, f.primary)
		f.claim(t, id, root.ID, root, f.primary)
		task := nativeFallbackTask{id: id}
		reportAdvanceQuota(t, task, testUserID, nativeRelease(t, task))
		var current string
		dbfx.QueryRow(t, "SELECT id FROM agent_task_queue WHERE retry_of_task_id=$1", id).Scan(&current)
		stop(t, withChatTestWorkspaceCtx(t, newRequest(http.MethodPost, "/api/tasks/"+id+"/cancel", nil)), id, current)
	})
}
