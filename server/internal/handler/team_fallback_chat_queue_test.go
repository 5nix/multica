package handler

import (
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func newFallbackQueueChat(t *testing.T) (nativeFallbackFixture, string, nativeFallbackTask) {
	t.Helper()
	f := newNativeFallback(t, true)
	// Leave a spare slot so the agent concurrency limit cannot mask a session ordering bug.
	dbfx.Exec(t, `UPDATE agent SET max_concurrent_tasks=2 WHERE id=$1`, f.agent)
	session := createHandlerTestChatSession(t, f.agent)
	dbfx.Cleanup(t, `DELETE FROM agent_task_queue WHERE chat_session_id=$1`, session)
	dbfx.Cleanup(t, `DELETE FROM task_token WHERE workspace_id=$1 AND agent_id=$2`, testWorkspaceID, f.agent)
	dbfx.Cleanup(t, `DELETE FROM task_supplement_capability WHERE task_id IN (SELECT id FROM agent_task_queue WHERE chat_session_id=$1)`, session)
	dbfx.Cleanup(t, `DELETE FROM chat_message WHERE chat_session_id=$1`, session)
	dbfx.Cleanup(t, `DELETE FROM chat_task_supplement WHERE chat_session_id=$1`, session)
	dbfx.Cleanup(t, `DELETE FROM chat_draft_restore WHERE chat_session_id=$1`, session)

	first := sendChatGuidance(t, session, map[string]any{"content": "first turn"})
	if first.Queued || first.Steered || first.TaskID == "" {
		t.Fatalf("unexpected first turn: %+v", first)
	}
	assertFallbackChatRoute(t, session, first.TaskID, f.backup.RuntimeID, "queued", false)
	return f, session, nativeFallbackTask{id: first.TaskID}
}

func assertFallbackChatRoute(t *testing.T, session, task, runtime, status string, waiting bool) {
	t.Helper()
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue q
		JOIN team_task_fallback f ON f.task_id=q.id AND f.agent_id=q.agent_id
		WHERE q.chat_session_id=$1 AND q.id=$2 AND q.runtime_id=$3 AND q.status=$4
		  AND f.waiting=$5 AND f.root_task_id=q.id AND q.context ? 'team_fallback'`,
		session, task, runtime, status, waiting); n != 1 {
		t.Fatalf("expected task %s on runtime %s with status=%s waiting=%v", task, runtime, status, waiting)
	}
}

func TestTeamFallbackChatQueueOrderAndCancellation(t *testing.T) {
	for _, state := range []string{"queued", "waiting", "dispatched", "running"} {
		t.Run(state, func(t *testing.T) {
			f, session, first := newFallbackQueueChat(t)
			status := state
			switch state {
			case "waiting":
				// The selected last row goes offline. Recovery of an earlier row
				// only helps new turns, never a request already on the last row.
				dbfx.Exec(t, `UPDATE agent_runtime SET status='offline', last_seen_at=now()-interval '1 hour' WHERE id=$1`, f.backup.RuntimeID)
				status = "queued"
			case "dispatched", "running":
				f.deliver(t, first, f.backup, false)
				if state == "running" {
					claim := nativeRelease(t, first)
					startGenerationTask(t, first, claim.RuntimeID, claim.DispatchedAt)
				}
			}

			f.recoverPrimary(t)
			second := sendChatGuidance(t, session, map[string]any{"content": "second turn"})
			if !second.Queued || second.Steered || second.TaskID == "" || second.TaskID == first.id {
				t.Fatalf("expected a separate queued turn behind %s: %+v", first.id, second)
			}
			assertFallbackChatRoute(t, session, second.TaskID, f.primary.RuntimeID, "queued", false)
			if got, _ := claimTaskByRuntimeForTest(t, f.primary.RuntimeID); got != nil {
				t.Fatalf("primary claimed %s ahead of %s (%s)", got.ID, first.id, state)
			}
			assertFallbackChatRoute(t, session, first.id, f.backup.RuntimeID, status, state == "waiting")
			assertFallbackChatRoute(t, session, second.TaskID, f.primary.RuntimeID, "queued", false)

			req := withChatTestWorkspaceCtx(t, newRequest(http.MethodPost, "/cancel", nil))
			var cancelled CancelTaskByUserResponse
			testutil.Call(t, testHandler.CancelTaskByUser, withURLParam(req, "taskId", first.id)).Want(http.StatusOK).JSON(&cancelled)
			if cancelled.ID != first.id || cancelled.Status != "cancelled" {
				t.Fatalf("cancelled task=%s status=%s, want %s cancelled", cancelled.ID, cancelled.Status, first.id)
			}
			f.deliver(t, nativeFallbackTask{id: second.TaskID}, f.primary, true)
		})
	}
}

func TestTeamFallbackChatQueueSteerStaysOnRunningTask(t *testing.T) {
	f, session, first := newFallbackQueueChat(t)
	f.deliver(t, first, f.backup, false)
	claim := nativeRelease(t, first)
	req := newOwnerDaemonRequest(http.MethodPost, "/start", map[string]any{
		"runtime_id": claim.RuntimeID, "dispatched_at": claim.DispatchedAt,
		"capabilities": []string{protocol.DaemonCapabilityTaskSupplementV1},
	})
	var started AgentTaskResponse
	testutil.Call(t, testHandler.StartTask, withURLParam(req, "taskId", first.id)).Want(http.StatusOK).JSON(&started)
	if started.SupplementCapability != protocol.DaemonCapabilityTaskSupplementV1 {
		t.Fatal("backup did not negotiate chat supplements")
	}
	f.recoverPrimary(t)
	sent := sendChatGuidance(t, session, map[string]any{"content": "additional guidance", "steer": true})
	if !sent.Steered || sent.Queued || sent.TaskID != first.id || sent.MessageTaskID != first.id {
		t.Fatalf("guidance did not follow the running task: %+v", sent)
	}
	assertFallbackChatRoute(t, session, first.id, f.backup.RuntimeID, "running", false)
	if n := dbfx.Count(t, `SELECT count(*) FROM chat_task_supplement WHERE chat_session_id=$1 AND task_id=$2 AND message_id=$3 AND status='pending'`, session, first.id, sent.MessageID); n != 1 {
		t.Fatalf("got %d pending supplements on the backup, want one", n)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE chat_session_id=$1`, session); n != 1 {
		t.Fatalf("got %d tasks after steering, want one", n)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM team_task_fallback WHERE agent_id=$1`, f.agent); n != 1 {
		t.Fatalf("got %d fallback records after steering, want one", n)
	}
}
