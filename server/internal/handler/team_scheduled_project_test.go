package handler

import (
	"slices"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/scheduler"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func fireProjectSchedule(t *testing.T, ap, trigger string) db.AutopilotRun {
	t.Helper()
	ctx := t.Context()
	job := scheduler.AutopilotScheduleDispatchJob(testPool, testHandler.Queries, testHandler.AutopilotService)
	var now time.Time
	dbfx.QueryRow(t, "SELECT now()").Scan(&now)
	scope := scheduler.Scope{Kind: scheduler.ScopeKindAutopilotTrigger, ID: trigger}
	scopes, err := job.Scopes(ctx, now)
	if err != nil || !slices.Contains(scopes, scope) {
		t.Fatalf("schedule %s missing from scopes: %v", trigger, err)
	}
	plans, err := job.PlansForScope(ctx, scope, now, scheduler.LatestPlanInfo{})
	if err != nil || len(plans) != 1 || !plans[0].Equal(now.UTC().Truncate(time.Minute)) {
		t.Fatalf("plans at %v = %v, err=%v", now, plans, err)
	}
	var run db.AutopilotRun
	for attempt := 1; attempt <= 2; attempt++ {
		result, err := job.Handler(ctx, scheduler.HandlerInput{Job: &job, Scope: scope, PlanTime: plans[0], Attempt: attempt})
		if err != nil || result.RowsAffected != 1 {
			t.Fatalf("schedule attempt %d: %+v, err=%v", attempt, result, err)
		}
		id, ok := result.Result["run_id"].(string)
		if !ok || id == "" || (attempt == 2 && id != uuidToString(run.ID)) {
			t.Fatalf("unexpected schedule result on attempt %d: %v", attempt, result.Result)
		}
		run, err = testHandler.Queries.GetAutopilotRun(ctx, parseUUID(id))
		if err != nil {
			t.Fatal(err)
		}
		if uuidToString(run.AutopilotID) != ap || uuidToString(run.TriggerID) != trigger || run.Source != "schedule" || !run.PlannedAt.Valid || !run.PlannedAt.Time.Equal(plans[0]) || result.Result["run_status"] != run.Status {
			t.Fatalf("unexpected run %s for trigger %s: source=%s status=%s planned=%v", id, trigger, run.Source, run.Status, run.PlannedAt)
		}
	}
	if n := dbfx.Count(t, "SELECT count(*) FROM autopilot_run WHERE autopilot_id=$1", ap); n != 1 {
		t.Fatalf("schedule retry produced %d runs", n)
	}
	return run
}

func newProjectSchedule(t *testing.T, f fallbackChatFixture, project, mode string) (string, string) {
	t.Helper()
	user := uuidToString(f.member.UserID)
	ap := dbfx.Insert(t, "autopilot", testutil.Cols{
		"workspace_id": testWorkspaceID, "project_id": project, "title": "Scheduled review " + project,
		"description": entryMessage, "assignee_type": "agent", "assignee_id": f.agent,
		"status": "active", "execution_mode": mode, "issue_title_template": "Scheduled work", "created_by_type": "member", "created_by_id": testUserID,
	})
	// The publisher retains access even when the trigger owner loses it.
	trigger := dbfx.Insert(t, "autopilot_trigger", testutil.Cols{
		"autopilot_id": ap, "kind": "schedule", "enabled": true, "cron_expression": "* * * * *", "timezone": "UTC",
		"created_at":        testutil.Raw("now() - interval '2 minutes'"),
		"published_by_type": "member", "published_by_id": testUserID, "created_by_type": "member", "created_by_id": user,
	})
	dbfx.Cleanup(t, "DELETE FROM autopilot_run WHERE autopilot_id=$1", ap)
	dbfx.Cleanup(t, "DELETE FROM agent_task_queue WHERE agent_id=$1", f.agent)
	return ap, trigger
}

func TestTeamScheduledProject(t *testing.T) {
	for _, mode := range []string{"run_only", "create_issue"} {
		for _, scenario := range []string{"primary offline", "all offline", "revoked before schedule", "revoked before claim", "revoked before wait"} {
			t.Run(mode+"/"+scenario, func(t *testing.T) {
				f := newFallbackChat(t, true)
				f.capabilities = "task-scoped-repos-v1"
				user := uuidToString(f.member.UserID)
				project := dbfx.Project(t, "Scheduled review", testutil.Cols{"visibility": projectaccess.VisibilityPrivate})
				addProjectMemberRow(t, project, testUserID)
				addProjectMemberRow(t, project, user)
				setHandlerTestWorkspaceRepos(t, []map[string]string{{"url": entryWorkspaceRepo}})
				dbfx.Insert(t, "project_resource", testutil.Cols{
					"workspace_id": testWorkspaceID, "project_id": project, "position": 0,
					"resource_type": "github_repo", "resource_ref": `{"url":"` + entryProjectRepo + `"}`,
				})
				ap, trigger := newProjectSchedule(t, f, project, mode)
				revoke := func() { dbfx.Exec(t, "DELETE FROM project_member WHERE project_id=$1 AND user_id=$2", project, user) }
				want := f.backup
				if scenario == "all offline" {
					waitBackupOffline(t, f.nativeFallbackFixture)
					want = f.primary
				}
				if scenario == "revoked before schedule" {
					revoke()
				}
				run := fireProjectSchedule(t, ap, trigger)
				count := dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE agent_id=$1", f.agent)
				if run.IssueID.Valid {
					cleanupAutopilotChildIssue(t, uuidToString(run.IssueID))
				}
				if mode == "run_only" && (run.IssueID.Valid || dbfx.Count(t, "SELECT count(*) FROM issue WHERE project_id=$1", project) != 0) {
					t.Fatal("run_only created an issue")
				}
				if scenario == "revoked before schedule" {
					if run.Status != "skipped" || run.ReasonCode.String != "project_access_blocked" || run.IssueID.Valid || run.TaskID.Valid || count != 0 {
						t.Fatalf("revoked schedule status=%s reason=%s tasks=%d", run.Status, run.ReasonCode.String, count)
					}
					return
				}
				expectedStatus := "running"
				if mode == "create_issue" {
					expectedStatus = "issue_created"
				}
				if run.Status != expectedStatus || !run.TaskID.Valid || count != 1 {
					t.Fatalf("schedule status=%s reason=%s tasks=%d", run.Status, run.ReasonCode.String, count)
				}
				task, err := testHandler.Queries.GetAgentTask(t.Context(), run.TaskID)
				if err != nil {
					t.Fatal(err)
				}
				id := uuidToString(task.ID)
				if (mode == "run_only" && task.AutopilotRunID != run.ID) || (mode == "create_issue") != run.IssueID.Valid || task.IssueID != run.IssueID {
					t.Fatal("scheduled task is not linked to the expected run or issue")
				}
				if task.Status != "queued" || uuidToString(task.RuntimeID) != want.RuntimeID ||
					task.OriginatorSource.String != "trigger_owner" || task.OriginatorUserID != f.member.UserID || task.AccountableUserID != f.member.UserID {
					t.Fatalf("task %s status=%s runtime=%s source=%s originator=%s accountable=%s, want queued on %s by trigger owner %s", id, task.Status, uuidToString(task.RuntimeID), task.OriginatorSource.String, uuidToString(task.OriginatorUserID), uuidToString(task.AccountableUserID), want.RuntimeID, user)
				}
				assertNoDelivery := func() {
					t.Helper()
					got := decodeBatchClaim(t, postBatchClaimWithCapabilities(t, testWorkspaceID, []string{f.primary.RuntimeID, f.backup.RuntimeID}, 1, f.capabilities))
					if len(got.Tasks) != 0 || dbfx.Count(t, "SELECT count(*) FROM task_token WHERE task_id=$1", id) != 0 {
						t.Fatal("unexpected delivery or token")
					}
				}
				switch scenario {
				case "revoked before wait":
					revoke()
					waitBackupOffline(t, f.nativeFallbackFixture)
					assertNoDelivery()
					if dbfx.Count(t, "SELECT count(*) FROM team_task_fallback WHERE task_id=$1 AND waiting", id) != 1 {
						t.Fatal("expected revoked task to enter waiting")
					}
					assertWaitNotices(t, id, user, 0)
					return
				case "revoked before claim":
					revoke()
					assertNoDelivery()
					return
				case "all offline":
					assertWaitNotices(t, id, user, 1)
					for range 2 {
						assertNoDelivery()
					}
					assertWaitNotices(t, id, user, 1)
					dbfx.Exec(t, "UPDATE agent_runtime SET status='online',last_seen_at=now() WHERE id=$1", f.backup.RuntimeID)
				case "primary offline":
					f.recoverPrimary(t)
				}
				got := f.deliver(t, nativeFallbackTask{id: id, issue: uuidToString(run.IssueID)}, f.backup, scenario == "all offline")
				if mode == "run_only" && (got.AutopilotID != ap || got.AutopilotRunID != uuidToString(run.ID) || got.AutopilotSource != "schedule" || got.AutopilotDescription != entryMessage) {
					t.Fatal("delivery lost scheduled run or instructions")
				}
				if got.InitiatorType != "member" || got.InitiatorID != user || got.AccountableUserID != user {
					t.Fatalf("delivery initiator=%s/%s accountable=%s, want %s", got.InitiatorType, got.InitiatorID, got.AccountableUserID, user)
				}
				if got.ProjectID != project || len(got.Repos) != 1 || got.Repos[0].URL != entryProjectRepo {
					t.Fatalf("delivery project=%s repo count=%d, want project %s with its repository", got.ProjectID, len(got.Repos), project)
				}
				if scenario == "all offline" {
					assertWaitNotices(t, id, user, 1)
				}
			})
		}
	}
}
