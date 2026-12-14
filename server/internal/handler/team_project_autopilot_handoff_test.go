package handler

import (
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestTeamProjectRunHandoff(t *testing.T) {
	for _, scenario := range []string{"retry", "preflight quota", "stop", "concurrent stop", "concurrent completion", "retired run", "instructions changed", "revoked", "unconfirmed release", "old worker"} {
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
			if scenario == "stop" || scenario == "concurrent stop" {
				req := newRequest(http.MethodPost, "/cancel", nil)
				var out CancelTaskByUserResponse
				testutil.Call(t, testHandler.CancelTaskByUser, withChatTestWorkspaceCtx(t, withURLParam(req, "taskId", got.ID))).Want(http.StatusOK).JSON(&out)
				if out.ID != child || out.Status != "cancelled" {
					t.Fatal("old stop missed the retry")
				}
				if scenario == "concurrent stop" {
					syncConcurrentRunCallbacks(t, child)
				}
				syncTask(child)
				if dbfx.Count(t, "SELECT count(*) FROM autopilot_run WHERE id=$1 AND status='failed' AND reason_code='member_cancelled' AND task_id=$2", first.run, child) != 1 {
					t.Fatal("expected a settled run with a member stop reason")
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
			if scenario == "concurrent completion" {
				req := newOwnerDaemonRequest(http.MethodPost, "/complete", map[string]string{"runtime_id": next.RuntimeID, "dispatched_at": *next.DispatchedAt, "output": "done"})
				testutil.Call(t, testHandler.CompleteTask, withURLParam(req, "taskId", child)).Want(http.StatusOK)
				syncConcurrentRunCallbacks(t, child)
				syncTask(first.id)
				if dbfx.Count(t, "SELECT count(*) FROM autopilot_run WHERE id=$1 AND status='completed' AND task_id=$2", first.run, child) != 1 {
					t.Fatal("expected a completed retry")
				}
			}
		})
	}
}

func TestTeamProjectRunDispatch(t *testing.T) {
	for _, scenario := range []string{"assigned", "target failed", "transferred twice", "cancel after transfer completed", "delivered before completion", "stopped retry", "concurrent delivery", "concurrent failure"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			f := newFallbackChat(t, true)
			f.useTrae(t, &f.primary)
			f.recoverPrimary(t)
			project := dbfx.Project(t, "Shared automation", testutil.Cols{"visibility": projectaccess.VisibilityPrivate})
			addProjectMemberRow(t, project, testUserID)
			addProjectMemberRow(t, project, uuidToString(f.member.UserID))
			linkBoardRepository(t, project)
			initial := f
			if scenario != "stopped retry" {
				initial.agent = createHandlerTestAgent(t, "Original author", []byte("[]"))
			}
			first := startProjectEntry(t, &initial, "create_issue", project, false)
			dbfx.Cleanup(t, "DELETE FROM agent_task_queue WHERE issue_id=$1", first.issue)
			check := func(want string) {
				t.Helper()
				run, err := testHandler.Queries.GetAutopilotRun(ctx, parseUUID(first.run))
				if err != nil || run.Status != want || uuidToString(run.TaskID) != first.id || uuidToString(run.IssueID) != first.issue {
					t.Fatalf("want %s on original dispatch, got %s (%s) err=%v", want, run.Status, run.FailureReason.String, err)
				}
			}
			syncTask := func(id string) {
				t.Helper()
				task, err := testHandler.Queries.GetAgentTask(ctx, parseUUID(id))
				if err != nil {
					t.Fatal(err)
				}
				testHandler.AutopilotService.SyncRunFromLinkedIssueTask(ctx, task)
			}
			deliver := func() {
				t.Helper()
				dbfx.Exec(t, "UPDATE issue SET status='in_review' WHERE id=$1", first.issue)
				issue, err := testHandler.Queries.GetIssue(ctx, parseUUID(first.issue))
				if err != nil {
					t.Fatal(err)
				}
				testHandler.AutopilotService.SyncRunFromIssue(ctx, issue)
			}
			if scenario == "stopped retry" {
				got := claimProjectWork(t, f.primary.RuntimeID, true)
				if got == nil || got.ID != first.id || !got.ProjectHandoff.Valid() {
					t.Fatal("missing initial dispatch")
				}
				report := startTraeDisconnect(t, *got, testUserID)
				report.ExecutionRelease.ProjectHandoff = got.ProjectHandoff
				report.ExecutionRelease.ProjectEditDigest = got.ProjectHandoff.Digest()
				testutil.Call(t, testHandler.FailTask, withURLParam(newOwnerDaemonRequest(http.MethodPost, "/fail", report), "taskId", first.id)).Want(http.StatusOK)
				var child string
				dbfx.QueryRow(t, "SELECT id FROM agent_task_queue WHERE retry_of_task_id=$1 AND status='deferred'", first.id).Scan(&child)
				var stopped CancelTaskByUserResponse
				testutil.Call(t, testHandler.CancelTaskByUser, withChatTestWorkspaceCtx(t, withURLParam(newRequest(http.MethodPost, "/cancel", nil), "taskId", first.id))).Want(http.StatusOK).JSON(&stopped)
				if stopped.ID != child || stopped.Status != "cancelled" {
					t.Fatal("stop missed the retry")
				}
				syncTask(first.id)
				check("issue_created")
				deliver()
				check("completed")
				return
			}
			current := first.id
			move := func(target string) {
				t.Helper()
				var changed ReassignTaskResponse
				testutil.Call(t, testHandler.ReassignTaskByUser, withChatTestWorkspaceCtx(t, reassignTaskRequest(testUserID, current, target))).Want(http.StatusOK).JSON(&changed)
				if changed.CancelledTask.ID != current || changed.CancelledTask.ReassignedToTaskID != changed.Task.ID || changed.Task.AgentID != target {
					t.Fatal("missing transfer")
				}
				current = changed.Task.ID
			}
			if scenario == "transferred twice" {
				move(createHandlerTestAgent(t, "Intermediate assignee", []byte("[]")))
			}
			move(f.agent)
			check("issue_created")
			got := claimProjectWork(t, f.primary.RuntimeID, true)
			if got == nil || got.ID != current || got.AccountableUserID != testUserID {
				t.Fatal("missing reassigned task or wrong attribution")
			}
			startGenerationTask(t, nativeFallbackTask{issue: first.issue, id: current}, got.RuntimeID, *got.DispatchedAt)
			if scenario == "target failed" || scenario == "concurrent failure" {
				if _, err := testHandler.TaskService.FailTask(ctx, parseUUID(current), "review failed", "", "", "", "agent_error", false, "", ""); err != nil {
					t.Fatal(err)
				}
				if scenario == "concurrent failure" {
					syncConcurrentRunCallbacks(t, current)
				}
				syncTask(current)
				check("failed")
				return
			}
			if scenario == "delivered before completion" {
				deliver()
				check("issue_created")
			}
			if _, err := testHandler.TaskService.CompleteTask(ctx, parseUUID(current), completeResult(t, "reviewed"), "", "", "", false, "", ""); err != nil {
				t.Fatal(err)
			}
			if scenario == "cancel after transfer completed" {
				check("issue_created")
				dbfx.Exec(t, "UPDATE issue SET status='cancelled' WHERE id=$1", first.issue)
				issue, err := testHandler.Queries.GetIssue(ctx, parseUUID(first.issue))
				if err != nil {
					t.Fatal(err)
				}
				testHandler.AutopilotService.SyncRunFromIssue(ctx, issue)
				check("completed")
				syncTask(first.id)
			}
			if scenario == "concurrent delivery" {
				syncConcurrentRunCallbacks(t, current)
			}
			syncTask(current)
			check("completed")
		})
	}
}

// Hold the run row until both listeners have read the same running attempt.
// Only one terminal update may publish the outcome.
func syncConcurrentRunCallbacks(t *testing.T, id string) {
	t.Helper()
	ctx := t.Context()
	svc := *testHandler.AutopilotService
	svc.Bus = events.New()
	var published atomic.Int32
	svc.Bus.Subscribe(protocol.EventAutopilotRunDone, func(events.Event) { published.Add(1) })
	task, err := svc.Queries.GetAgentTask(ctx, parseUUID(id))
	if err != nil {
		t.Fatal(err)
	}
	runID := task.AutopilotRunID
	settle := func() { svc.SyncRunFromTask(ctx, task) }
	callbacks := []func(){settle, settle}
	if task.IssueID.Valid {
		// A delivery event and the task event can race after reassignment.
		run, err := svc.Queries.GetAutopilotRunByIssue(ctx, task.IssueID)
		if err != nil {
			t.Fatal(err)
		}
		runID = run.ID
		dbfx.Exec(t, "UPDATE issue SET status='in_review' WHERE id=$1", task.IssueID)
		issue, err := svc.Queries.GetIssue(ctx, task.IssueID)
		if err != nil {
			t.Fatal(err)
		}
		callbacks[0] = func() { svc.SyncRunFromLinkedIssueTask(ctx, task) }
		callbacks[1] = func() { svc.SyncRunFromIssue(ctx, issue) }
	}
	tx, err := testPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	defer workers.Wait()
	defer tx.Rollback(ctx)
	var holder int
	if err := tx.QueryRow(ctx, "SELECT pg_backend_pid() FROM autopilot_run WHERE id=$1 AND status IN ('running','issue_created') FOR UPDATE", runID).Scan(&holder); err != nil {
		t.Fatal(err)
	}
	for _, callback := range callbacks {
		workers.Go(callback)
		holder = waitForWaiterPIDBlockedBy(t, holder, 5*time.Second)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	workers.Wait()
	if n := published.Load(); n != 1 {
		t.Fatalf("published %d run outcomes, want one", n)
	}
}
