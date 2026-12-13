package handler

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func (f fallbackChatFixture) messageRequest(body map[string]string) *http.Request {
	req := newRequestAs(uuidToString(f.member.UserID), http.MethodPost, "/api/chat-sessions/"+f.session+"/messages", body)
	req = req.WithContext(middleware.SetMemberContext(req.Context(), testWorkspaceID, f.member))
	return withURLParam(req, "sessionId", f.session)
}

func TestTeamFallbackChatBoundarySubmissionReplay(t *testing.T) {
	f := newFallbackChat(t, true)
	dbfx.Cleanup(t, "DELETE FROM chat_submission_receipt WHERE chat_session_id=$1", f.session)
	body := map[string]string{"content": "send once", "submission_id": uuid.NewString()}
	send := func() SendChatMessageResponse {
		t.Helper()
		var sent SendChatMessageResponse
		testutil.Call(t, testHandler.SendChatMessage, f.messageRequest(body)).Want(http.StatusCreated).JSON(&sent)
		return sent
	}
	first := send()
	replay := send()
	if first.TaskID == "" || first.MessageID == "" || replay.TaskID != first.TaskID || replay.MessageID != first.MessageID {
		t.Fatalf("replayed task/message = %q/%q, first = %q/%q", replay.TaskID, replay.MessageID, first.TaskID, first.MessageID)
	}
	if n := dbfx.Count(t, "SELECT count(*) FROM chat_message WHERE chat_session_id=$1 AND role='user'", f.session); n != 1 {
		t.Fatalf("got %d user messages, want one", n)
	}
	if n := dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE chat_session_id=$1", f.session); n != 1 {
		t.Fatalf("got %d tasks, want one", n)
	}
	if n := dbfx.Count(t, "SELECT count(*) FROM team_task_fallback WHERE agent_id=$1", f.agent); n != 1 {
		t.Fatalf("got %d fallback rows, want one", n)
	}
	f.claim(t, nativeFallbackTask{id: first.TaskID}, f.backup, false, body["content"])
}

func TestTeamFallbackChatBoundaryProjectSession(t *testing.T) {
	f := newFallbackChat(t, true)
	projectID := createChatProjectTestProject(t, testWorkspaceID, "Chat boundary", "")
	dbfx.Exec(t, "UPDATE chat_session SET project_id=$2 WHERE id=$1", f.session, projectID)
	task := f.send(t, "project turn", f.primary)
	if n := dbfx.Count(t, "SELECT count(*) FROM team_task_fallback WHERE task_id=$1", task.id); n != 0 {
		t.Fatalf("project task has %d fallback rows, want none", n)
	}
	claimed, err := testHandler.TaskService.ClaimTaskForRuntime(t.Context(), parseUUID(f.backup.RuntimeID))
	if err != nil {
		t.Fatal(err)
	}
	if claimed != nil {
		t.Fatalf("backup claimed task %s", uuidToString(claimed.ID))
	}
	f.recoverPrimary(t)
	got := f.deliver(t, task, f.primary, false)
	if got.ProjectID != projectID {
		t.Fatalf("primary received project %q, want %q", got.ProjectID, projectID)
	}
}

func TestTeamFallbackChatBoundaryInvokeRevoked(t *testing.T) {
	f := newFallbackChat(t, true)
	dbfx.Exec(t, "DELETE FROM agent_invocation_target WHERE agent_id=$1", f.agent)
	req := f.messageRequest(map[string]string{"content": "blocked turn"})
	var denied dispatchBlockedResponse
	testutil.Call(t, testHandler.SendChatMessage, req).Want(http.StatusForbidden).JSON(&denied)
	// An ordinary member loses the view gate before the invoke-only gate.
	if denied.Error != "you do not have access to this agent" {
		t.Fatalf("unexpected denial: %+v", denied)
	}
	if n := dbfx.Count(t, "SELECT count(*) FROM chat_message WHERE chat_session_id=$1", f.session); n != 0 {
		t.Fatalf("blocked send persisted %d messages", n)
	}
	if n := dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE chat_session_id=$1", f.session); n != 0 {
		t.Fatalf("blocked send created %d tasks", n)
	}
	if n := dbfx.Count(t, "SELECT count(*) FROM team_task_fallback WHERE agent_id=$1", f.agent); n != 0 {
		t.Fatalf("blocked send created %d fallback rows", n)
	}
}

func TestTeamFallbackChatProjectAddedWhileQueued(t *testing.T) {
	f := newFallbackChat(t, true)
	task := f.send(t, "before project binding", f.backup)
	projectID := createChatProjectTestProject(t, testWorkspaceID, "Later binding", "")
	dbfx.Exec(t, "UPDATE chat_session SET project_id=$2 WHERE id=$1", f.session, projectID)
	resp := postBatchClaim(t, testWorkspaceID, []string{f.backup.RuntimeID}, 1)
	if resp.Code != http.StatusOK {
		t.Fatalf("batch claim returned %d", resp.Code)
	}
	if n := dbfx.Count(t, "SELECT count(*) FROM task_token WHERE task_id=$1", task.id); n != 0 {
		t.Fatal("backup received a token after project binding")
	}
	if n := dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE id=$1 AND status='failed'", task.id); n != 1 {
		t.Fatal("queued chat did not retire after a project was attached")
	}
}
