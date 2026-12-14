package handler

import (
	"net/http"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
	"github.com/multica-ai/multica/server/pkg/taskfailure"
)

func startGenerationTask(t *testing.T, task nativeFallbackTask, runtimeID, dispatchedAt string) {
	t.Helper()
	req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+task.id+"/start", map[string]string{
		"runtime_id": runtimeID, "dispatched_at": dispatchedAt,
	})
	testutil.Call(t, testHandler.StartTask, withURLParam(req, "taskId", task.id)).Want(http.StatusOK)
}

func checkGenerationFailure(t *testing.T, task nativeFallbackTask, report protocol.TaskFailRequest, want string) {
	t.Helper()
	req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+task.id+"/fail", report)
	var resp AgentTaskResponse
	testutil.Call(t, testHandler.FailTask, withURLParam(req, "taskId", task.id)).Want(http.StatusOK).JSON(&resp)
	parent, err := testHandler.Queries.GetAgentTask(t.Context(), parseUUID(task.id))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != want || parent.Status != want {
		t.Fatalf("runtime=%q dispatched_at=%q: response=%s stored=%s, want %s", report.RuntimeID, report.DispatchedAt, resp.Status, parent.Status, want)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE retry_of_task_id=$1`, task.id); n != 0 {
		t.Fatalf("unexpected %d successors for %s", n, task.id)
	}
}

func TestTeamFallbackGenerationWithoutRelease(t *testing.T) {
	for _, name := range []string{"current", "legacy"} {
		t.Run(name, func(t *testing.T) {
			f := newNativeFallback(t, true)
			f.recoverPrimary(t)
			task := f.assign(t, f.primary)
			f.deliver(t, task, f.primary, false)
			claim := nativeRelease(t, task)
			report := protocol.TaskFailRequest{
				Error: "connection reset", FailureReason: taskfailure.ReasonAgentProviderNetwork.String(), NoToolCallsStarted: true,
			}
			if name == "current" {
				report.RuntimeID, report.DispatchedAt = claim.RuntimeID, claim.DispatchedAt
				dispatch, err := time.Parse(time.RFC3339Nano, claim.DispatchedAt)
				if err != nil {
					t.Fatal(err)
				}
				stale := report
				stale.DispatchedAt = dispatch.Add(-time.Minute).Format(time.RFC3339Nano)
				wrongRuntime := report
				wrongRuntime.RuntimeID = f.backup.RuntimeID
				onlyTime, onlyRuntime := report, report
				onlyTime.RuntimeID, onlyRuntime.DispatchedAt = "", ""
				for _, status := range []string{"dispatched", "running"} {
					if status == "running" {
						startGenerationTask(t, task, claim.RuntimeID, claim.DispatchedAt)
					}
					for _, invalid := range []protocol.TaskFailRequest{stale, wrongRuntime, onlyTime, onlyRuntime} {
						checkGenerationFailure(t, task, invalid, status)
					}
				}
			} else {
				startGenerationTask(t, task, claim.RuntimeID, claim.DispatchedAt)
			}
			checkGenerationFailure(t, task, report, "failed")
		})
	}
}

func TestTeamFallbackGenerationScratchRelease(t *testing.T) {
	for _, name := range []string{"different pinned directory", "revoked release", "other grant generation", "other grant runtime", "contradictory generation"} {
		t.Run(name, func(t *testing.T) {
			f := newNativeFallback(t, true)
			f.useTrae(t, &f.primary)
			f.recoverPrimary(t)
			task := f.assign(t, f.primary)
			claim := claimScratchIssue(t, f, task, false)
			report := startScratchDisconnect(t, claim, testUserID)
			if dbfx.Count(t, `SELECT count(*) FROM team_task_fallback WHERE task_id=$1 AND release_runtime_id=$2 AND release_dispatched_at=$3::text::timestamptz`, task.id, claim.RuntimeID, *claim.DispatchedAt) != 1 {
				t.Fatal("missing server release grant for current dispatch")
			}
			pinned := "/tmp/other/tasks/" + task.id
			switch name {
			case "contradictory generation":
				report.ExecutionRelease.RuntimeID = f.backup.RuntimeID
				checkGenerationFailure(t, task, report, "running")
				return
			case "revoked release":
				dbfx.Exec(t, `UPDATE team_task_fallback SET release_dispatched_at=NULL WHERE task_id=$1`, task.id)
			case "other grant generation":
				dbfx.Exec(t, `UPDATE team_task_fallback SET release_dispatched_at=release_dispatched_at-interval '1 second' WHERE task_id=$1`, task.id)
			case "other grant runtime":
				dbfx.Exec(t, `UPDATE team_task_fallback SET release_runtime_id=$2 WHERE task_id=$1`, task.id, f.backup.RuntimeID)
			case "different pinned directory":
				req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+task.id+"/session", PinTaskSessionRequest{SessionID: report.SessionID, WorkDir: pinned})
				testutil.Call(t, testHandler.PinTaskSession, withURLParam(req, "taskId", task.id)).Want(http.StatusNoContent)
			}
			checkGenerationFailure(t, task, report, "failed")
			if name == "different pinned directory" && dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE id=$1 AND work_dir=$2`, task.id, pinned) != 1 {
				t.Fatal("failure report replaced a pinned directory")
			}
		})
	}
}

func TestTeamFallbackGenerationRedelivery(t *testing.T) {
	f := newNativeFallback(t, true)
	f.useTrae(t, &f.primary)
	f.recoverPrimary(t)
	task := f.assign(t, f.primary)
	first := f.deliver(t, task, f.primary, false)
	if !first.ExecutionReleaseSupported || first.DispatchedAt == nil {
		t.Fatal("first dispatch did not receive a scratch grant")
	}
	// Expire the original, unstarted lease. Project context on the second
	// delivery disqualifies that generation from scratch retries.
	project := dbfx.Project(t, "New project for redelivery")
	dbfx.Exec(t, `UPDATE issue SET project_id=$2 WHERE id=$1`, task.issue, project)
	dbfx.Exec(t, `UPDATE agent_task_queue SET dispatched_at=now()-interval '10 minutes', prepare_lease_expires_at=NULL WHERE id=$1`, task.id)
	second := f.deliver(t, task, f.primary, false)
	if second.DispatchedAt == nil || *first.DispatchedAt == *second.DispatchedAt || second.ExecutionReleaseSupported || second.ProjectID != project {
		t.Fatal("redelivery did not reevaluate the scratch grant")
	}
	if dbfx.Count(t, `SELECT count(*) FROM team_task_fallback WHERE task_id=$1 AND release_runtime_id IS NULL AND release_dispatched_at IS NULL`, task.id) != 1 {
		t.Fatal("redelivery retained the previous grant")
	}
	stale := protocol.TaskFailRequest{RuntimeID: first.RuntimeID, DispatchedAt: *first.DispatchedAt, Error: "late preparation failure"}
	checkGenerationFailure(t, task, stale, "dispatched")
	startGenerationTask(t, task, second.RuntimeID, *second.DispatchedAt)
	checkGenerationFailure(t, task, stale, "running")
}
