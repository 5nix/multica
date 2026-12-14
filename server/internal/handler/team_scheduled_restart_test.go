package handler

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/scheduler"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// A second manager must not acknowledge a dispatch with no task, even if the
// first runner stops as soon as the new issue becomes externally visible.
func TestTeamScheduledRestart(t *testing.T) {
	for _, mode := range []string{"create_issue", "run_only"} {
		t.Run(mode, func(t *testing.T) {
			f := newFallbackChat(t, true)
			f.capabilities = "task-scoped-repos-v1"
			waitBackupOffline(t, f.nativeFallbackFixture)
			user := uuidToString(f.member.UserID)
			project := dbfx.Project(t, "Restart", testutil.Cols{"visibility": "private"})
			addProjectMemberRow(t, project, testUserID)
			addProjectMemberRow(t, project, user)
			ap, trigger := newProjectSchedule(t, f, project, mode)
			var now time.Time
			dbfx.QueryRow(t, "SELECT now()").Scan(&now)
			now = now.UTC()
			// A daily slot keeps the planned time stable across minute boundaries.
			dbfx.Exec(t, "UPDATE autopilot_trigger SET cron_expression=$2 WHERE id=$1", trigger, fmt.Sprintf("%d %d * * *", now.Minute(), now.Hour()))
			name := scheduler.JobNameAutopilotScheduleDispatch + "-" + trigger
			dbfx.Cleanup(t, "DELETE FROM sys_cron_executions WHERE job_name=$1", name)
			ctx, stop := context.WithTimeout(t.Context(), 15*time.Second)
			defer stop()
			firstCtx, crash := context.WithCancel(ctx)
			defer crash()
			published := make(chan struct{})
			pause := func() { close(published); <-firstCtx.Done() }
			manager := func(id string) *scheduler.Manager {
				svc := *testHandler.AutopilotService
				svc.Bus = events.New()
				job := scheduler.AutopilotScheduleDispatchJob(testPool, testHandler.Queries, &svc)
				job.Name = name
				// Restrict both the sweep and dispatch to this test's trigger.
				scopes := job.Scopes
				job.Scopes = func(ctx context.Context, at time.Time) ([]scheduler.Scope, error) {
					all, err := scopes(ctx, at)
					target := scheduler.Scope{Kind: scheduler.ScopeKindAutopilotTrigger, ID: trigger}
					if err != nil || !slices.Contains(all, target) {
						return nil, fmt.Errorf("missing trigger %s: %v", trigger, err)
					}
					return []scheduler.Scope{target}, nil
				}
				if id == "first" {
					if mode == "create_issue" {
						svc.Bus.Subscribe(protocol.EventIssueCreated, func(events.Event) { pause() })
					} else {
						dispatch := job.Handler
						job.Handler = func(ctx context.Context, in scheduler.HandlerInput) (scheduler.HandlerResult, error) {
							result, err := dispatch(ctx, in)
							if err == nil {
								pause()
							}
							return result, err
						}
					}
				}
				m := scheduler.NewManager(testPool, scheduler.Options{RunnerID: id})
				if err := m.Register(job); err != nil {
					t.Fatal(err)
				}
				return m
			}
			first := manager("first")
			done := make(chan struct{})
			var firstErr error
			go func() { defer close(done); firstErr = first.RunOnce(firstCtx) }()
			defer func() { crash(); <-done }()
			select {
			case <-published:
			case <-done:
				t.Fatalf("first dispatch ended before publication: %v", firstErr)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			var run string
			dbfx.QueryRow(t, "SELECT id FROM autopilot_run WHERE autopilot_id=$1 AND planned_at=$2", ap, now.Truncate(time.Minute)).Scan(&run)
			var task nativeFallbackTask
			if mode == "create_issue" {
				dbfx.QueryRow(t, "SELECT issue_id FROM autopilot_run WHERE id=$1", run).Scan(&task.issue)
				cleanupAutopilotChildIssue(t, task.issue)
			}
			tick := func(id string) {
				if err := manager(id).RunOnce(ctx); err != nil {
					t.Fatal(err)
				}
			}
			tick("contender")
			if dbfx.Count(t, "SELECT count(*) FROM sys_cron_executions WHERE job_name=$1 AND status='RUNNING' AND attempt=1 AND runner_id='first'", name) != 1 {
				t.Fatal("live lease was not respected")
			}
			dbfx.Exec(t, "UPDATE sys_cron_executions SET stale_after=now()-interval '1 second' WHERE job_name=$1", name)
			tick("replacement")
			crash()
			<-done
			tick("restart")
			if dbfx.Count(t, "SELECT count(*) FROM sys_cron_executions WHERE job_name=$1 AND status='SUCCESS' AND attempt=2 AND runner_id='replacement' AND result->>'run_id'=$2", name, run) != 1 {
				t.Fatal("replacement did not commit the original occurrence")
			}
			if dbfx.Count(t, "SELECT count(*) FROM autopilot_run WHERE autopilot_id=$1", ap) != 1 {
				t.Fatal("duplicate run")
			}
			if dbfx.Count(t, `SELECT count(*) FROM autopilot_run r JOIN agent_task_queue q ON q.id=r.task_id
 JOIN team_task_fallback f ON f.task_id=q.id WHERE r.id=$1 AND q.agent_id=$2 AND q.status='queued' AND f.waiting`, run, f.agent) != 1 {
				t.Fatalf("scheduler acknowledged %s with no linked waiting task", mode)
			}
			dbfx.QueryRow(t, "SELECT task_id FROM autopilot_run WHERE id=$1", run).Scan(&task.id)
			if dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE agent_id=$1", f.agent) != 1 {
				t.Fatal("duplicate task")
			}
			assertWaitNotices(t, task.id, user, 1)
			dbfx.Exec(t, "UPDATE agent_runtime SET status='online',last_seen_at=now() WHERE id=$1", f.backup.RuntimeID)
			got := f.deliver(t, task, f.backup, true)
			if got.ProjectID != project || got.InitiatorID != user {
				t.Fatal("lost scheduled project or principal")
			}
			assertWaitNotices(t, task.id, user, 1)
		})
	}
}

// Pause at the first downstream write transaction, after admission has
// committed but before either an issue or a task has been created.
type scheduleRecoveryTx struct {
	before func()
}

func (s *scheduleRecoveryTx) Begin(ctx context.Context) (pgx.Tx, error) {
	if before := s.before; before != nil {
		s.before = nil
		before()
	}
	return testPool.Begin(ctx)
}

func TestTeamScheduledLateRunner(t *testing.T) {
	for _, mode := range []string{"create_issue", "run_only"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			f := newFallbackChat(t, true)
			waitBackupOffline(t, f.nativeFallbackFixture)
			project := dbfx.Project(t, "Late runner", testutil.Cols{"visibility": "private"})
			addProjectMemberRow(t, project, testUserID)
			addProjectMemberRow(t, project, uuidToString(f.member.UserID))
			apID, trigger := newProjectSchedule(t, f, project, mode)
			dbfx.Cleanup(t, "DELETE FROM issue WHERE project_id=$1", project)
			ap, err := testHandler.Queries.GetAutopilot(ctx, parseUUID(apID))
			if err != nil {
				t.Fatal(err)
			}
			plan := time.Now().UTC().Truncate(time.Minute)
			var original string
			interleaved := &scheduleRecoveryTx{before: func() {
				dbfx.QueryRow(t, "SELECT id FROM autopilot_run WHERE autopilot_id=$1 AND planned_at=$2", apID, plan).Scan(&original)
				n, err := testHandler.Queries.RecoverPartialAutopilotRun(ctx, parseUUID(original))
				if err != nil || n != 1 {
					t.Fatalf("failed to take over pending plan: %d, %v", n, err)
				}
			}}
			svc := *testHandler.AutopilotService
			svc.TxStarter = interleaved
			svc.TaskSvc = &service.TaskService{Queries: svc.Queries, TxStarter: interleaved, Bus: svc.Bus, FeatureFlags: testHandler.FeatureFlags}
			dispatch := func(s *service.AutopilotService) (*db.AutopilotRun, error) {
				return s.DispatchAutopilotForPlan(ctx, ap, parseUUID(trigger), "schedule", nil, plan)
			}
			if _, err := dispatch(&svc); err == nil || original == "" {
				t.Fatal("old runner acknowledged a recovered plan")
			}
			if dbfx.Count(t, "SELECT count(*) FROM autopilot_run WHERE id=$1 AND status='failed' AND planned_at IS NULL AND issue_id IS NULL AND task_id IS NULL", original) != 1 ||
				dbfx.Count(t, "SELECT count(*) FROM issue WHERE project_id=$1", project) != 0 ||
				dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE agent_id=$1", f.agent) != 0 {
				t.Fatal("late runner committed work after recovery")
			}
			run, err := dispatch(testHandler.AutopilotService)
			if err != nil || run == nil || !run.TaskID.Valid || uuidToString(run.ID) == original || dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE agent_id=$1", f.agent) != 1 {
				t.Fatalf("missing replacement task: %v", err)
			}
			assertWaitNotices(t, uuidToString(run.TaskID), uuidToString(f.member.UserID), 1)
		})
	}
}
