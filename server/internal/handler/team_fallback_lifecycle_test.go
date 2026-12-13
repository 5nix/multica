package handler

import (
	"testing"

	"github.com/multica-ai/multica/server/internal/featureflags"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
	"github.com/multica-ai/multica/server/pkg/taskfailure"
)

func TestTeamFallbackNativeQueuedModelChanged(t *testing.T) {
	f := newNativeFallback(t, true)
	f.recoverPrimary(t)
	task := f.assign(t, f.primary)
	dbfx.Exec(t, `UPDATE agent SET model='replacement-model' WHERE id=$1`, f.agent)
	if got, _ := claimTaskByRuntimeForTest(t, f.primary.RuntimeID); got != nil {
		t.Fatalf("delivered task %s after model change", got.ID)
	}
	old, err := testHandler.Queries.GetAgentTask(t.Context(), parseUUID(task.id))
	if err != nil {
		t.Fatal(err)
	}
	if old.Status != "cancelled" && !(old.Status == "failed" && old.FailureReason.String == taskfailure.ReasonInvalidTaskIdentity.String()) {
		t.Fatalf("stale task status=%s reason=%s", old.Status, old.FailureReason.String)
	}
	active, err := testHandler.Queries.HasActiveTaskForIssue(t.Context(), parseUUID(task.issue))
	if err != nil || active {
		t.Fatalf("issue still active=%v err=%v", active, err)
	}
}

func TestTeamFallbackNativePrimaryAfterBackupRevocation(t *testing.T) {
	f := newNativeFallback(t, true)
	f.recoverPrimary(t)
	owner, _ := createEphemeralMember(t, testWorkspaceID, "backup-owner", "member")
	dbfx.Exec(t, `UPDATE agent_runtime SET owner_id=$2, shared_with=ARRAY[$3::uuid] WHERE id=$1`, f.backup.RuntimeID, owner, testUserID)
	dbfx.Exec(t, `UPDATE agent_runtime SET shared_with='{}' WHERE id=$1`, f.backup.RuntimeID)
	task := f.assign(t, f.primary)
	f.deliver(t, task, f.primary, false)
}

func TestTeamFallbackNativeDisabledSweep(t *testing.T) {
	f := newNativeFallback(t, true)
	marked := f.assign(t, f.backup)
	plain := newNativeFallback(t, true)
	plain.recoverPrimary(t)
	dbfx.Exec(t, `UPDATE team_agent_fallback SET rows=rows-1, version=version+1 WHERE agent_id=$1 AND workspace_id=$2`, plain.agent, testWorkspaceID)
	ordinary := plain.assign(t, plain.primary)
	for id, want := range map[string]bool{marked.id: true, ordinary.id: false} {
		var got bool
		dbfx.QueryRow(t, `SELECT COALESCE(context ? 'team_fallback', false) FROM agent_task_queue WHERE id=$1`, id).Scan(&got)
		if got != want {
			t.Fatalf("task %s fallback marker=%v, want %v", id, got, want)
		}
	}
	withFeatureFlag(t, testHandler, featureflags.TeamFallback, false)
	_, err := testHandler.TaskService.ExpireStaleQueuedTasks(t.Context(), db.ExpireStaleQueuedTasksParams{ReconnectGraceSecs: 3600, MaxPerTick: 100})
	if err != nil {
		t.Fatal(err)
	}
	old, err := testHandler.Queries.GetAgentTask(t.Context(), parseUUID(marked.id))
	if err != nil {
		t.Fatal(err)
	}
	if old.Status != "failed" && old.Status != "cancelled" {
		t.Fatalf("marked task status after sweep=%s", old.Status)
	}
	plain.deliver(t, ordinary, plain.primary, false)
}

func TestTeamFallbackNativeDeferredOffline(t *testing.T) {
	f := newNativeFallback(t, true)
	f.recoverPrimary(t)
	task := f.assign(t, f.primary)
	f.deliver(t, task, f.primary, false)
	svc := testHandler.TaskService
	id := parseUUID(task.id)
	if _, err := svc.StartTask(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.FailTaskWithTransition(t.Context(), id, protocol.TaskFailRequest{
		Error: "connection reset", FailureReason: taskfailure.ReasonAgentProviderNetwork.String(),
		NoToolCallsStarted: true, ExecutionRelease: nativeRelease(t, task),
	}); err != nil {
		t.Fatal(err)
	}
	retry := nativeFallbackTask{issue: task.issue}
	dbfx.QueryRow(t, `SELECT q.id FROM agent_task_queue q JOIN team_task_fallback f ON f.task_id=q.id
		WHERE q.retry_of_task_id=$1 AND q.runtime_id=$2 AND q.status='deferred' AND q.fire_at IS NOT NULL`,
		task.id, f.primary.RuntimeID).Scan(&retry.id)
	dbfx.Exec(t, `UPDATE agent_runtime SET status='offline', last_seen_at=now()-interval '1 hour' WHERE id=$1`, f.primary.RuntimeID)
	dbfx.Exec(t, `UPDATE agent_task_queue SET fire_at=now()-interval '1 second' WHERE id=$1`, retry.id)
	f.deliver(t, retry, f.backup, true)
}

func TestTeamFallbackConcurrentFailureReports(t *testing.T) {
	f := newNativeFallback(t, true)
	f.recoverPrimary(t)
	task := f.assign(t, f.primary)
	f.deliver(t, task, f.primary, false)
	id := parseUUID(task.id)
	svc := testHandler.TaskService
	if _, err := svc.StartTask(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	report := protocol.TaskFailRequest{
		Error: "quota exhausted", FailureReason: taskfailure.ReasonAgentProviderQuotaLimit.String(),
		NoToolCallsStarted: true, ExecutionRelease: nativeRelease(t, task),
	}
	type result struct {
		transition bool
		err        error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	ctx := t.Context()
	for range 2 {
		go func() {
			<-start
			_, transition, err := svc.FailTaskWithTransition(ctx, id, report)
			results <- result{transition, err}
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first.err != nil || second.err != nil || first.transition == second.transition {
		t.Fatalf("expected one terminal transition, got %+v and %+v", first, second)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE retry_of_task_id=$1`, id); n != 1 {
		t.Fatalf("created %d successors", n)
	}
	child := nativeFallbackTask{issue: task.issue}
	dbfx.QueryRow(t, `SELECT id FROM agent_task_queue WHERE retry_of_task_id=$1`, id).Scan(&child.id)
	f.deliver(t, child, f.backup, true)
}

func TestTeamFallbackNoSwitchOnBusyRuntime(t *testing.T) {
	f := newNativeFallback(t, true)
	f.recoverPrimary(t)
	dbfx.Exec(t, `UPDATE agent SET max_concurrent_tasks=2 WHERE id=$1`, f.agent)
	dbfx.Exec(t, `UPDATE agent_runtime SET max_concurrent_tasks=1 WHERE id=$1`, f.primary.RuntimeID)
	first := f.assign(t, f.primary)
	f.deliver(t, first, f.primary, false)
	next := f.assign(t, f.primary)
	batch := decodeBatchClaim(t, postBatchClaim(t, testWorkspaceID, []string{f.primary.RuntimeID, f.backup.RuntimeID}, 2))
	if len(batch.Tasks) != 0 {
		t.Fatal("a busy runtime was bypassed")
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE id=$1 AND status='queued' AND runtime_id=$2`, next.id, f.primary.RuntimeID); n != 1 {
		t.Fatal("task lost its position on the primary")
	}
	if _, err := testHandler.TaskService.CancelTask(t.Context(), parseUUID(first.id)); err != nil {
		t.Fatal(err)
	}
	f.deliver(t, next, f.primary, true)
}
