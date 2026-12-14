package handler

import (
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestTeamProjectSupersededRetry(t *testing.T) {
	for _, tc := range []struct {
		name          string
		missedByRerun bool
	}{
		{"rerun clears pending retry", false},
		{"claim clears retry missed by rerun", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, project, base, issue, _ := newProjectWork(t)
			first := claimProjectWork(t, f.primary.RuntimeID, true)
			if first == nil || first.IssueID != issue || first.DispatchedAt == nil || !first.ProjectHandoff.Valid() || !first.ProjectCreateSupported {
				t.Fatal("missing initial project claim")
			}
			report := startTraeDisconnect(t, *first, testUserID)
			first.ProjectHandoff.Files = []protocol.ProjectEdit{{Path: "draft.txt", Created: true, Content: []byte("unfinished")}}
			report.ExecutionRelease.ProjectHandoff = first.ProjectHandoff
			report.ExecutionRelease.ProjectEditDigest = first.ProjectHandoff.Digest()
			fail := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+first.ID+"/fail", report)
			testutil.Call(t, testHandler.FailTask, withURLParam(fail, "taskId", first.ID)).Want(http.StatusOK)
			var retry string
			dbfx.QueryRow(t, `SELECT q.id FROM agent_task_queue q JOIN team_task_fallback f ON f.task_id=q.id
                WHERE q.issue_id=$1 AND q.agent_id=$2 AND q.retry_of_task_id=$3 AND q.status='deferred'
                AND f.project_handoff IS NOT NULL`, issue, f.agent, first.ID).Scan(&retry)

			if tc.missedByRerun {
				// Keep the retry outside the pending slot until the manual enqueue commits.
				dbfx.Exec(t, "UPDATE agent_task_queue SET status='running' WHERE id=$1", retry)
			}
			req := newRequest(http.MethodPost, "/api/tasks/"+first.ID+"/rerun", map[string]bool{"fresh": true})
			var next AgentTaskResponse
			testutil.Call(t, testHandler.RerunTaskByUser, withChatTestWorkspaceCtx(t, withURLParam(req, "taskId", first.ID))).Want(http.StatusAccepted).JSON(&next)
			if tc.missedByRerun {
				dbfx.Exec(t, "UPDATE agent_task_queue SET status='deferred', fire_at=now()-interval '1 second' WHERE id=$1 AND status='running'", retry)
				if taskStatus(t, retry) != "deferred" || dbfx.Count(t, "SELECT count(*) FROM team_task_fallback WHERE task_id=$1 AND project_handoff IS NOT NULL", retry) != 1 {
					t.Fatal("expected a deferred draft alongside the manual rerun before claim")
				}
			} else if taskStatus(t, retry) != "cancelled" {
				t.Fatal("manual rerun left the retry pending")
			}

			fresh := claimProjectWork(t, f.primary.RuntimeID, true)
			if fresh == nil || fresh.ID != next.ID || fresh.IssueID != issue || fresh.ProjectID != project || fresh.DispatchedAt == nil ||
				fresh.PriorSessionID != "" || fresh.PriorWorkDir != "" || fresh.ProjectHandoffDigest != "" ||
				!fresh.ProjectHandoff.Valid() || fresh.ProjectHandoff.Checkout.Ref != base || len(fresh.ProjectHandoff.Files) != 0 {
				t.Fatal("expected a clean primary rerun at the project revision")
			}
			if dbfx.Count(t, `SELECT count(*) FROM agent_task_queue q JOIN team_task_fallback f ON f.task_id=q.id
                WHERE q.id=$1 AND q.rerun_of_task_id=$2 AND q.agent_id=$3 AND q.retry_of_task_id IS NULL
                AND q.attempt=1 AND f.root_task_id=q.id AND f.row_index=0 AND f.retries=0 AND f.project_handoff IS NULL`, next.ID, first.ID, f.agent) != 1 {
				t.Fatal("manual rerun did not start an independent chain")
			}
			if taskStatus(t, first.ID) != "failed" || taskStatus(t, retry) != "cancelled" {
				t.Fatal("superseded chain did not terminate")
			}
			for _, id := range []string{first.ID, retry} {
				if dbfx.Count(t, `SELECT count(*) FROM team_task_fallback WHERE task_id=$1
                    AND (project_handoff IS NOT NULL OR release_project IS NOT NULL)`, id) != 0 {
					t.Errorf("terminal task %s retained project data", id)
				}
			}
			startGenerationTask(t, nativeFallbackTask{issue: issue, id: fresh.ID}, fresh.RuntimeID, *fresh.DispatchedAt)
			for _, id := range []string{first.ID, retry} {
				stop := newRequest(http.MethodPost, "/api/issues/"+issue+"/tasks/"+id+"/cancel", nil)
				testutil.Call(t, testHandler.CancelTask, withURLParams(stop, "id", issue, "taskId", id)).Want(http.StatusOK)
			}
			if taskStatus(t, next.ID) != "running" || taskStatus(t, retry) != "cancelled" || taskCountFor(t, issue, f.agent) != 3 {
				t.Fatal("stale stop affected the independent run or revived a retry")
			}
		})
	}
}
