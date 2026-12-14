package handler

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func waitBackupOffline(t *testing.T, f nativeFallbackFixture) {
	t.Helper()
	dbfx.Exec(t, "UPDATE agent_runtime SET status='offline',last_seen_at=now()-interval '1 hour' WHERE id=$1 AND workspace_id=$2", f.backup.RuntimeID, testWorkspaceID)
}

func assertWaitNotices(t *testing.T, id, user string, want int) {
	t.Helper()
	dbfx.Cleanup(t, "DELETE FROM inbox_item WHERE workspace_id=$1 AND details->>'task_id'=$2 AND type='app_action_result'", testWorkspaceID, id)
	if n := dbfx.Count(t, `SELECT count(*) FROM inbox_item WHERE workspace_id=$1 AND details->>'task_id'=$2 AND type='app_action_result'`, testWorkspaceID, id); n != want {
		t.Fatalf("got %d waiting notices for task %s, want %d", n, id, want)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM inbox_item WHERE workspace_id=$1 AND recipient_type='member' AND recipient_id=$2
        AND type='app_action_result' AND severity='info' AND actor_type='system' AND actor_id IS NULL AND issue_id IS NULL
        AND title='Task waiting for an available runtime' AND body='The task will resume automatically when a runtime becomes available.'
        AND details=jsonb_build_object('task_id',$3::text)`, testWorkspaceID, user, id); n != want {
		t.Fatal("unexpected waiting notice audience or payload")
	}
}

func TestTeamFallbackWaitInitialRecovery(t *testing.T) {
	f := newNativeFallback(t, true)
	waitBackupOffline(t, f)
	task := f.assign(t, f.primary)
	assertWaitNotices(t, task.id, testUserID, 1)
	svc := testHandler.TaskService
	for range 3 {
		for _, id := range []string{f.primary.RuntimeID, f.backup.RuntimeID} {
			got, err := svc.ClaimTaskForRuntime(t.Context(), parseUUID(id))
			if err != nil || got != nil {
				t.Fatalf("waiting claim=%v err=%v", got != nil, err)
			}
		}
	}
	assertWaitNotices(t, task.id, testUserID, 1)
	backup := []pgtype.UUID{parseUUID(f.backup.RuntimeID)}
	dbfx.Exec(t, "UPDATE agent_runtime SET status='online',last_seen_at=now() WHERE id=$1", f.backup.RuntimeID)
	svc.RefreshTeamFallback(t.Context(), backup)
	f.recoverPrimary(t)
	svc.RefreshTeamFallback(t.Context(), []pgtype.UUID{parseUUID(f.primary.RuntimeID)})
	f.deliver(t, task, f.backup, true)
	next := f.assign(t, f.primary)
	assertWaitNotices(t, next.id, testUserID, 0)
}

func TestTeamFallbackWaitRollbackConcurrentRefreshAndCancel(t *testing.T) {
	f := newNativeFallback(t, true)
	task := f.assign(t, f.backup)
	waitBackupOffline(t, f)
	ctx := t.Context()
	ids := []pgtype.UUID{parseUUID(f.backup.RuntimeID)}
	bus := events.New()
	var published atomic.Int32
	bus.Subscribe(protocol.EventInboxNew, func(e events.Event) {
		published.Add(1)
		var committed bool
		if err := testPool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM team_task_fallback f JOIN inbox_item i
            ON i.workspace_id=f.workspace_id AND i.details->>'task_id'=f.task_id::text
            WHERE f.task_id=$1 AND f.waiting AND i.recipient_id=$2)`, task.id, testUserID).Scan(&committed); err != nil || !committed {
			t.Errorf("notice published before commit: %v", err)
		}
	})
	svc := service.NewTaskService(testHandler.Queries, rollbackOnCommitTxStarter{pool: testPool}, nil, bus)
	svc.FeatureFlags = testHandler.FeatureFlags
	svc.RefreshTeamFallback(ctx, ids)
	assertWaitNotices(t, task.id, testUserID, 0)
	if published.Load() != 0 || dbfx.Count(t, "SELECT count(*) FROM team_task_fallback WHERE task_id=$1 AND waiting", task.id) != 0 {
		t.Fatal("rolled back wait became visible")
	}
	svc.TxStarter = testPool
	refresh := func() {
		var group sync.WaitGroup
		start := make(chan struct{})
		for range 4 {
			group.Go(func() { <-start; svc.RefreshTeamFallback(ctx, ids) })
		}
		close(start)
		group.Wait()
	}
	refresh()
	assertWaitNotices(t, task.id, testUserID, 1)
	dbfx.Exec(t, "UPDATE agent_runtime SET status='online',last_seen_at=now() WHERE id=$1", f.backup.RuntimeID)
	refresh()
	waitBackupOffline(t, f)
	refresh()
	assertWaitNotices(t, task.id, testUserID, 2)
	if published.Load() != 2 {
		t.Fatalf("got %d inbox events for two waits", published.Load())
	}
	if _, err := testHandler.TaskService.CancelTask(ctx, parseUUID(task.id)); err != nil {
		t.Fatal(err)
	}
	dbfx.Exec(t, "UPDATE agent_runtime SET status='online',last_seen_at=now() WHERE id=$1", f.backup.RuntimeID)
	refresh()
	if got, err := testHandler.TaskService.ClaimTaskForRuntime(ctx, ids[0]); err != nil || got != nil {
		t.Fatalf("claim after cancel=%v err=%v", got != nil, err)
	}
	assertWaitNotices(t, task.id, testUserID, 2)
}

func TestTeamFallbackWaitChatAudience(t *testing.T) {
	for _, revoke := range []bool{false, true} {
		f := newFallbackChat(t, true)
		task := f.send(t, "private message", f.backup)
		if revoke {
			dbfx.Exec(t, "DELETE FROM agent_invocation_target WHERE agent_id=$1", f.agent)
		}
		waitBackupOffline(t, f.nativeFallbackFixture)
		ids := []pgtype.UUID{parseUUID(f.backup.RuntimeID)}
		testHandler.TaskService.RefreshTeamFallback(t.Context(), ids)
		assertFallbackChatRoute(t, f.session, task.id, f.backup.RuntimeID, "queued", true)
		want := 1
		if revoke {
			want = 0
		}
		assertWaitNotices(t, task.id, uuidToString(f.member.UserID), want)
	}
}

func TestTeamFallbackWaitDiscussion(t *testing.T) {
	f := newFallbackDoc(t, true)
	user, _ := createEphemeralMember(t, testWorkspaceID, "discussion-author", "member")
	comment := f.post(t, user, "", "private text")
	id := f.queued(t, 1, comment.ID, comment, f.backup)
	waitBackupOffline(t, f.nativeFallbackFixture)
	testHandler.TaskService.RefreshTeamFallback(t.Context(), []pgtype.UUID{parseUUID(f.backup.RuntimeID)})
	assertWaitNotices(t, id, user, 1)
}

func TestTeamFallbackWaitLastDispatch(t *testing.T) {
	f := newNativeFallback(t, true)
	task := f.assign(t, f.backup)
	f.deliver(t, task, f.backup, false)
	svc := testHandler.TaskService
	claim, err := testHandler.Queries.GetAgentTask(t.Context(), parseUUID(task.id))
	if err != nil {
		t.Fatal(err)
	}
	waitBackupOffline(t, f)
	if changed, err := svc.SettleUnavailableFallback(t.Context(), claim); err != nil || !changed {
		t.Fatalf("settled=%v err=%v", changed, err)
	}
	if changed, err := svc.SettleUnavailableFallback(t.Context(), claim); changed || !errors.Is(err, service.ErrClaimGenerationSuperseded) {
		t.Fatalf("stale dispatch settled=%v err=%v", changed, err)
	}
	child := nativeFallbackTask{issue: task.issue}
	dbfx.QueryRow(t, `SELECT q.id FROM agent_task_queue q JOIN team_task_fallback f ON f.task_id=q.id
        WHERE q.retry_of_task_id=$1 AND q.status='queued' AND f.waiting AND f.row_index=1`, task.id).Scan(&child.id)
	if taskCountFor(t, task.issue, f.agent) != 2 {
		t.Fatal("duplicate successor")
	}
	assertWaitNotices(t, child.id, testUserID, 1)
	dbfx.Exec(t, "UPDATE agent_runtime SET status='online',last_seen_at=now() WHERE id=$1", f.backup.RuntimeID)
	f.deliver(t, child, f.backup, false)
}

func TestTeamFallbackWaitProjectAccessLost(t *testing.T) {
	f := newNativeFallback(t, true)
	project := dbfx.Project(t, "Private", testutil.Cols{"visibility": "private"})
	task := f.assign(t, f.backup)
	dbfx.Exec(t, "UPDATE issue SET project_id=$2 WHERE id=$1 AND workspace_id=$3", task.issue, project, testWorkspaceID)
	waitBackupOffline(t, f)
	ids := []pgtype.UUID{parseUUID(f.backup.RuntimeID)}
	testHandler.TaskService.RefreshTeamFallback(t.Context(), ids)
	if dbfx.Count(t, "SELECT count(*) FROM team_task_fallback WHERE task_id=$1 AND waiting", task.id) != 1 {
		t.Fatal("expected a waiting route")
	}
	assertWaitNotices(t, task.id, testUserID, 0)
	addProjectMemberRow(t, project, testUserID)
	testHandler.TaskService.RefreshTeamFallback(t.Context(), ids)
	assertWaitNotices(t, task.id, testUserID, 0)
}

func TestTeamFallbackWaitDisabled(t *testing.T) {
	f := newNativeFallback(t, false)
	waitBackupOffline(t, f)
	task := f.assign(t, f.primary)
	testHandler.TaskService.RefreshTeamFallback(t.Context(), []pgtype.UUID{parseUUID(f.primary.RuntimeID)})
	assertWaitNotices(t, task.id, testUserID, 0)
	if dbfx.Count(t, "SELECT count(*) FROM team_task_fallback WHERE task_id=$1", task.id) != 0 {
		t.Fatal("disabled routing created a wait")
	}
}
