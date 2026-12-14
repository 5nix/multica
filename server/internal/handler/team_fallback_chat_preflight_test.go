package handler

import (
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestTeamFallbackChatPreflightQuota(t *testing.T) {
	f := newFallbackChat(t, true)
	f.recoverPrimary(t)
	ctx := t.Context()
	first := f.send(t, "original turn", f.primary)
	f.claim(t, first, f.primary, false, "original turn")
	release := nativeRelease(t, first)

	// Queue the next turn before the successor exists to exercise ordering.
	later := f.send(t, "independent turn", f.primary)
	if later.id == first.id {
		t.Fatal("expected a separate task for the later turn")
	}
	reportAdvanceQuota(t, first, testUserID, release)

	assertQueue := func() {
		t.Helper()
		if n := dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE chat_session_id=$1", f.session); n != 3 {
			t.Fatalf("got %d chat tasks, want two turns and one successor", n)
		}
		if n := dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE retry_of_task_id=$1", first.id); n != 1 {
			t.Fatalf("got %d successors for the original turn, want one", n)
		}
	}
	assertQueue()
	child := nativeFallbackTask{}
	dbfx.QueryRow(t, `SELECT q.id FROM agent_task_queue q JOIN team_task_fallback f ON f.task_id=q.id
		WHERE q.retry_of_task_id=$1 AND f.root_task_id=$1 AND f.row_index=1
		AND q.chat_session_id=$2 AND q.agent_id=$3 AND q.runtime_id=$4 AND q.initiator_user_id=$5
		AND q.status='queued' AND q.force_fresh_session`,
		first.id, f.session, f.agent, f.backup.RuntimeID, f.member.UserID).Scan(&child.id)
	assertTaskInputOwner(t, ctx, child.id, first.id)
	assertTaskInputOwner(t, ctx, later.id, later.id)
	got := f.deliver(t, child, f.backup, true)
	if got.ChatSessionID != f.session || got.ChatMessage != "original turn" || got.PriorSessionID != "" || got.PriorWorkDir != "" {
		t.Fatalf("unexpected backup delivery chat=%s input=%q session=%q workdir=%q", got.ChatSessionID, got.ChatMessage, got.PriorSessionID, got.PriorWorkDir)
	}

	stale := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+first.id+"/start", map[string]string{
		"runtime_id": release.RuntimeID, "dispatched_at": release.DispatchedAt,
	})
	testutil.Call(t, testHandler.StartTask, withURLParam(stale, "taskId", first.id)).Want(http.StatusConflict)
	assertQueue()
	id := parseUUID(child.id)
	if _, err := testHandler.TaskService.StartTask(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := testHandler.TaskService.CompleteTask(ctx, id, completeResult(t, "original reply"), "backup-session", "/tmp/backup-chat", "", false, "", ""); err != nil {
		t.Fatal(err)
	}
	f.claim(t, later, f.backup, false, "independent turn")
	assertQueue()
}

func TestTeamFallbackChatPreflightRunningFailureDoesNotReplay(t *testing.T) {
	f := newFallbackChat(t, true)
	f.recoverPrimary(t)
	task := f.send(t, "run once", f.primary)
	f.claim(t, task, f.primary, false, "run once")
	release := nativeRelease(t, task)
	id := parseUUID(task.id)
	if _, err := testHandler.TaskService.StartTask(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	report := protocol.TaskFailRequest{
		RuntimeID: release.RuntimeID, DispatchedAt: release.DispatchedAt, Error: "ordinary execution failure",
	}
	fail := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+task.id+"/fail", report)
	testutil.Call(t, testHandler.FailTask, withURLParam(fail, "taskId", task.id)).Want(http.StatusOK)
	parent, err := testHandler.Queries.GetAgentTask(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if parent.Status != "failed" {
		t.Fatalf("got original task status %s, want failed", parent.Status)
	}
	if n := dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE chat_session_id=$1 OR retry_of_task_id=$2", f.session, id); n != 1 {
		t.Fatalf("got %d tasks after running failure, want only the original", n)
	}
}
