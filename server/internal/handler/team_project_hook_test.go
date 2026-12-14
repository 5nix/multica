package handler

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestTeamProjectHook(t *testing.T) {
	for _, mode := range []string{"run_only", "create_issue"} {
		for _, scenario := range []string{"primary offline", "overlapping delivery", "all offline", "revoked before admission", "revoked after admission", "revoked before wait"} {
			t.Run(mode+"/"+scenario, func(t *testing.T) {
				ctx := t.Context()
				f := newFallbackChat(t, true)
				user := uuidToString(f.member.UserID)
				project := dbfx.Project(t, "Webhook review", testutil.Cols{"visibility": projectaccess.VisibilityPrivate})
				addProjectMemberRow(t, project, testUserID)
				addProjectMemberRow(t, project, user)
				apID, trigger := newProjectSchedule(t, f, project, mode)
				dbfx.Exec(t, "UPDATE autopilot_trigger SET kind='webhook', cron_expression=NULL WHERE id=$1", trigger)
				dbfx.Cleanup(t, "DELETE FROM issue WHERE project_id=$1", project)
				ap, err := testHandler.Queries.GetAutopilot(ctx, parseUUID(apID))
				if err != nil {
					t.Fatal(err)
				}
				revoke := func() { dbfx.Exec(t, "DELETE FROM project_member WHERE project_id=$1 AND user_id=$2", project, user) }
				wantStatus, wantTasks, wantIssues := "running", 1, 0
				if mode == "create_issue" {
					wantStatus, wantIssues = "issue_created", 1
				}
				delivery := parseUUID(uuid.NewString())
				payload := []byte(`{"event":"review"}`)
				triggerID := parseUUID(trigger)
				var admittedID pgtype.UUID
				wantRuntime := f.backup.RuntimeID
				switch scenario {
				case "all offline":
					waitBackupOffline(t, f.nativeFallbackFixture)
					wantRuntime = f.primary.RuntimeID
				case "revoked before admission", "revoked after admission":
					if scenario == "revoked after admission" {
						admitted, err := testHandler.AutopilotService.AdmitAutopilotWebhookDelivery(ctx, ap, triggerID, payload, delivery)
						if err != nil || admitted == nil || admitted.Status != wantStatus || admitted.TaskID.Valid || admitted.IssueID.Valid {
							t.Fatalf("expected admission without dispatch: %v", err)
						}
						admittedID = admitted.ID
					}
					revoke()
					wantStatus, wantTasks, wantIssues = "skipped", 0, 0
				}

				var run db.AutopilotRun
				for attempt := 1; attempt <= 2; attempt++ {
					svc := *testHandler.AutopilotService
					var winner pgtype.UUID
					if scenario == "overlapping delivery" && attempt == 1 {
						// Reclaim after both callers have observed the same unlinked run.
						tx := &scheduleRecoveryTx{before: func() {
							other, err := testHandler.AutopilotService.DispatchAutopilotForWebhookDelivery(ctx, ap, triggerID, payload, delivery)
							if err != nil || other == nil || !other.TaskID.Valid {
								t.Fatalf("reclaimed delivery: %v", err)
							}
							winner = other.TaskID
						}}
						svc.TxStarter = tx
						svc.TaskSvc = &service.TaskService{Queries: svc.Queries, TxStarter: tx, Bus: svc.Bus, FeatureFlags: testHandler.FeatureFlags}
					}
					result, err := svc.DispatchAutopilotForWebhookDelivery(ctx, ap, triggerID, payload, delivery)
					if err != nil || result == nil {
						t.Fatalf("dispatch %d: %v", attempt, err)
					}
					if scenario == "overlapping delivery" && attempt == 1 && (!winner.Valid || result.TaskID != winner) {
						t.Fatalf("a reclaimed delivery queued a second task: %d tasks", dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE agent_id=$1", f.agent))
					}
					saved, err := testHandler.Queries.GetAutopilotRunByWebhookDelivery(ctx, delivery)
					if err != nil {
						t.Fatal(err)
					}
					if saved.ID != result.ID || saved.AutopilotID != ap.ID || saved.TriggerID != triggerID || saved.Source != "webhook" || saved.WebhookDeliveryID != delivery || saved.PlannedAt.Valid {
						t.Fatalf("dispatch %d lost webhook identity", attempt)
					}
					if admittedID.Valid && saved.ID != admittedID {
						t.Fatal("dispatch replaced the admitted run")
					}
					if attempt == 2 && (saved.ID != run.ID || saved.TaskID != run.TaskID || saved.IssueID != run.IssueID) {
						t.Fatal("retry replaced the run, task or issue")
					}
					run = saved
					runs := dbfx.Count(t, "SELECT count(*) FROM autopilot_run WHERE autopilot_id=$1", apID)
					tasks := dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE agent_id=$1", f.agent)
					issues := dbfx.Count(t, "SELECT count(*) FROM issue WHERE project_id=$1", project)
					if runs != 1 || tasks != wantTasks || issues != wantIssues || run.Status != wantStatus || run.TaskID.Valid != (wantTasks == 1) || run.IssueID.Valid != (wantIssues == 1) {
						t.Fatalf("dispatch %d: status=%s reason=%s runs=%d tasks=%d issues=%d", attempt, run.Status, run.ReasonCode.String, runs, tasks, issues)
					}
				}
				if wantStatus == "skipped" {
					if run.ReasonCode.String != "project_access_blocked" {
						t.Fatalf("skip reason=%s", run.ReasonCode.String)
					}
					return
				}
				if run.IssueID.Valid && dbfx.Count(t, "SELECT count(*) FROM issue WHERE id=$1 AND project_id=$2", run.IssueID, project) != 1 {
					t.Fatal("webhook issue does not belong to the project")
				}
				task, err := testHandler.Queries.GetAgentTask(ctx, run.TaskID)
				if err != nil {
					t.Fatal(err)
				}
				id := uuidToString(task.ID)
				if task.AgentID != ap.AssigneeID || task.Status != "queued" || uuidToString(task.RuntimeID) != wantRuntime || task.IssueID != run.IssueID || (mode == "run_only" && task.AutopilotRunID != run.ID) {
					t.Fatalf("unexpected queued task %s status=%s runtime=%s", id, task.Status, uuidToString(task.RuntimeID))
				}
				if task.OriginatorSource.String != "trigger_owner" || task.OriginatorUserID != f.member.UserID || task.AccountableUserID != f.member.UserID {
					t.Fatal("task must belong to the trigger creator")
				}
				svc := testHandler.TaskService
				runtimes := []pgtype.UUID{parseUUID(f.primary.RuntimeID), parseUUID(f.backup.RuntimeID)}
				if scenario == "revoked before wait" {
					revoke()
					waitBackupOffline(t, f.nativeFallbackFixture)
					svc.RefreshTeamFallback(ctx, runtimes)
					if dbfx.Count(t, "SELECT count(*) FROM team_task_fallback WHERE task_id=$1 AND waiting", id) != 1 {
						t.Fatal("task did not enter waiting after revocation")
					}
					assertWaitNotices(t, id, user, 0)
					return
				}
				if scenario == "all offline" {
					assertWaitNotices(t, id, user, 1)
					for _, runtime := range runtimes {
						got, err := svc.ClaimTaskForRuntime(ctx, runtime)
						if err != nil || got != nil {
							t.Fatalf("offline claim returned task=%t err=%v", got != nil, err)
						}
					}
					assertWaitNotices(t, id, user, 1)
					dbfx.Exec(t, "UPDATE agent_runtime SET status='online',last_seen_at=now() WHERE id=$1", f.backup.RuntimeID)
				} else {
					f.recoverPrimary(t)
				}
				got, err := svc.ClaimTaskForRuntime(ctx, parseUUID(f.backup.RuntimeID))
				if err != nil || got == nil {
					t.Fatalf("backup claim: %v", err)
				}
				if got.ID != task.ID || uuidToString(got.RuntimeID) != f.backup.RuntimeID || got.OriginatorUserID != f.member.UserID || got.AccountableUserID != f.member.UserID {
					t.Fatal("backup did not retain the original task and creator")
				}
				if scenario == "all offline" {
					assertWaitNotices(t, id, user, 1)
				} else {
					assertWaitNotices(t, id, user, 0)
				}
			})
		}
	}
}

// Admit through HTTP, let the first consumer stop after acquiring its lease,
// then process the same durable event with a fresh worker.
func recoverProjectHook(t *testing.T, f fallbackChatFixture, project, mode string, revoke bool) db.AutopilotRun {
	t.Helper()
	ctx := t.Context()
	id, trigger := newProjectSchedule(t, f, project, mode)
	token, err := generateWebhookToken()
	if err != nil {
		t.Fatal(err)
	}
	dbfx.Exec(t, "UPDATE autopilot_trigger SET kind='webhook',cron_expression=NULL,webhook_token=$2 WHERE id=$1", trigger, token)
	dbfx.Cleanup(t, "DELETE FROM webhook_delivery WHERE trigger_id=$1", trigger)
	dbfx.Cleanup(t, "DELETE FROM issue WHERE origin_type='autopilot' AND origin_id=$1", id)
	body := map[string]string{"event": "review"}
	headers := map[string]string{"Idempotency-Key": uuid.NewString()}
	delivery := requireAcceptedWebhookResponse(t, postWebhook(t, token, body, headers))
	q := testHandler.Queries
	initial, err := q.GetAutopilotRunByWebhookDelivery(ctx, parseUUID(delivery))
	if err != nil || initial.TaskID.Valid || initial.IssueID.Valid || initial.TriggerID != parseUUID(trigger) {
		t.Fatalf("unexpected admission: %v", err)
	}
	duplicate := func() {
		t.Helper()
		resp := postWebhook(t, token, body, headers)
		var got map[string]any
		if resp.Code != http.StatusOK || json.Unmarshal(resp.Body.Bytes(), &got) != nil || got["status"] != "duplicate" || got["delivery_id"] != delivery || got["run_id"] != uuidToString(initial.ID) {
			t.Fatalf("duplicate did not reuse the admitted delivery and run: HTTP %d", resp.Code)
		}
	}
	duplicate()
	// Put only this fixture at the front of the shared test queue.
	dbfx.Exec(t, "UPDATE webhook_delivery SET available_at='2000-01-01' WHERE id=$1", delivery)
	first, err := q.ClaimQueuedWebhookDelivery(ctx)
	if err != nil || first.ID != parseUUID(delivery) || !first.LeaseToken.Valid {
		t.Fatalf("first claim: %v", err)
	}
	if revoke {
		dbfx.Exec(t, "DELETE FROM project_member WHERE project_id=$1 AND user_id=$2", project, f.member.UserID)
	}
	dbfx.Exec(t, "UPDATE webhook_delivery SET lease_expires_at=now()-interval '1 second' WHERE id=$1", delivery)
	replacement := NewWebhookDeliveryWorker(testHandler)
	if worked, err := replacement.ProcessNext(ctx); err != nil || !worked {
		t.Fatalf("replacement: %v", err)
	}
	if err := testHandler.WebhookDeliveryWorker.complete(ctx, first, deliveryStatusFailed, pgtype.UUID{}, "late result"); err != nil {
		t.Fatal(err)
	}
	saved, err := q.GetWebhookDelivery(ctx, first.ID)
	if err != nil || saved.AutopilotRunID != initial.ID || saved.Status != deliveryStatusDispatched {
		t.Fatalf("recovery: %s %v", saved.Status, err)
	}
	duplicate()
	run, err := q.GetAutopilotRun(ctx, initial.ID)
	if err != nil || dbfx.Count(t, "SELECT count(*) FROM autopilot_run WHERE autopilot_id=$1", id) != 1 {
		t.Fatalf("recovered run: %v", err)
	}
	if revoke {
		if run.Status != "skipped" || run.ReasonCode.String != "project_access_blocked" || run.TaskID.Valid || run.IssueID.Valid || dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE agent_id=$1", f.agent) != 0 {
			t.Fatal("revoked delivery created work")
		}
		return run
	}
	if !run.TaskID.Valid || run.IssueID.Valid != (mode == "create_issue") {
		t.Fatalf("missing recovered task: %s", run.Status)
	}
	return run
}

func TestTeamProjectHookQueue(t *testing.T) {
	for _, mode := range []string{"run_only", "create_issue"} {
		for _, scenario := range []string{"recovered", "revoked"} {
			t.Run(mode+"/"+scenario, func(t *testing.T) {
				f := newFallbackChat(t, true)
				f.capabilities = "task-scoped-repos-v1"
				waitBackupOffline(t, f.nativeFallbackFixture)
				user := uuidToString(f.member.UserID)
				project := dbfx.Project(t, "Delivery recovery", testutil.Cols{"visibility": projectaccess.VisibilityPrivate})
				addProjectMemberRow(t, project, testUserID)
				addProjectMemberRow(t, project, user)
				run := recoverProjectHook(t, f, project, mode, scenario == "revoked")
				if scenario == "revoked" {
					return
				}
				task := nativeFallbackTask{id: uuidToString(run.TaskID), issue: uuidToString(run.IssueID)}
				assertWaitNotices(t, task.id, user, 1)
				dbfx.Exec(t, "UPDATE agent_runtime SET status='online',last_seen_at=now() WHERE id=$1", f.backup.RuntimeID)
				got := f.deliver(t, task, f.backup, true)
				if got.ProjectID != project || got.InitiatorID != user || dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE agent_id=$1", f.agent) != 1 {
					t.Fatal("delivery did not keep its project, creator or unique task")
				}
				assertWaitNotices(t, task.id, user, 1)
			})
		}
	}
}
