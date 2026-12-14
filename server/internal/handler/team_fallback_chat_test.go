package handler

import (
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/teamfallback"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type fallbackChatFixture struct {
	nativeFallbackFixture
	member  db.Member
	session string
}

func newFallbackChat(t *testing.T, enabled bool) fallbackChatFixture {
	t.Helper()
	f := newNativeFallback(t, enabled)
	user, _ := createEphemeralMember(t, testWorkspaceID, "fallback-chat", "member")
	member, err := testHandler.Queries.GetMemberByUserAndWorkspace(t.Context(), db.GetMemberByUserAndWorkspaceParams{
		UserID: parseUUID(user), WorkspaceID: parseUUID(testWorkspaceID),
	})
	if err != nil {
		t.Fatal(err)
	}
	dbfx.Exec(t, "UPDATE agent SET visibility='workspace', permission_mode='public_to' WHERE id=$1", f.agent)
	dbfx.Exec(t, "INSERT INTO agent_invocation_target(agent_id,target_type,target_id) VALUES ($1,'workspace',$2)", f.agent, testWorkspaceID)
	dbfx.Cleanup(t, "DELETE FROM agent_invocation_target WHERE agent_id=$1", f.agent)
	session := dbfx.ChatSession(t, f.agent, testutil.Cols{
		"creator_id": user, "title": "Direct chat", "explicitly_created_at": testutil.Raw("now()"),
		"runtime_id": f.primary.RuntimeID, "session_id": "primary-session", "work_dir": "/tmp/primary-chat",
	})
	dbfx.Cleanup(t, "DELETE FROM agent_task_queue WHERE chat_session_id=$1", session)
	dbfx.Cleanup(t, "DELETE FROM task_token WHERE workspace_id=$1 AND agent_id=$2", testWorkspaceID, f.agent)
	dbfx.Cleanup(t, "DELETE FROM chat_message WHERE chat_session_id=$1", session)
	return fallbackChatFixture{nativeFallbackFixture: f, member: member, session: session}
}

func (f fallbackChatFixture) send(t *testing.T, content string, want teamfallback.Row) nativeFallbackTask {
	t.Helper()
	user := uuidToString(f.member.UserID)
	req := newRequestAs(user, http.MethodPost, "/api/chat-sessions/"+f.session+"/messages", map[string]string{"content": content})
	addFileTaskSession(t, req, user)
	req = req.WithContext(middleware.SetMemberContext(req.Context(), testWorkspaceID, f.member))
	var sent SendChatMessageResponse
	testutil.Call(t, testHandler.SendChatMessage, withURLParam(req, "sessionId", f.session)).Want(http.StatusCreated).JSON(&sent)
	task, err := testHandler.Queries.GetAgentTask(t.Context(), parseUUID(sent.TaskID))
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != "queued" || task.ChatSessionID != parseUUID(f.session) || task.InitiatorUserID != f.member.UserID || uuidToString(task.RuntimeID) != want.RuntimeID {
		t.Fatalf("task %s status=%s chat=%s initiator=%s runtime=%s, want queued chat=%s member=%s runtime=%s", sent.TaskID, task.Status, uuidToString(task.ChatSessionID), uuidToString(task.InitiatorUserID), uuidToString(task.RuntimeID), f.session, user, want.RuntimeID)
	}
	assertTaskInputOwner(t, t.Context(), sent.TaskID, sent.TaskID)
	input, err := testHandler.Queries.ListChatInputMessages(t.Context(), task.ID)
	if err != nil || len(input) != 1 || uuidToString(input[0].ID) != sent.MessageID || input[0].Content != content {
		t.Fatalf("task %s input=%+v err=%v", sent.TaskID, input, err)
	}
	return nativeFallbackTask{id: sent.TaskID}
}

func (f fallbackChatFixture) claim(t *testing.T, task nativeFallbackTask, row teamfallback.Row, batch bool, content string) AgentTaskResponse {
	t.Helper()
	got := f.deliver(t, task, row, batch)
	assertTaskInputOwner(t, t.Context(), task.id, task.id)
	if got.ChatSessionID != f.session || got.ChatSkillMessage == nil || *got.ChatSkillMessage != content ||
		!strings.HasSuffix(got.ChatMessage, content) || strings.Count(got.ChatMessage, content) != 1 {
		t.Fatalf("delivered chat=%s input=%q, want %s %q", got.ChatSessionID, got.ChatMessage, f.session, content)
	}
	return got
}

func TestTeamFallbackChatRecovery(t *testing.T) {
	for _, tc := range []struct {
		name             string
		offlineAfterSend bool
	}{
		{"offline at send", false},
		{"offline before claim", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFallbackChat(t, true)
			initial := f.backup
			if tc.offlineAfterSend {
				f.recoverPrimary(t)
				initial = f.primary
			}
			first := f.send(t, "first turn", initial)
			if tc.offlineAfterSend {
				dbfx.Exec(t, "UPDATE agent_runtime SET status='offline', last_seen_at=now()-interval '1 hour' WHERE id=$1", f.primary.RuntimeID)
			}
			backup := f.claim(t, first, f.backup, tc.offlineAfterSend, "first turn")
			if backup.PriorSessionID != "" || backup.PriorWorkDir != "" {
				t.Fatalf("backup inherited session=%q workdir=%q", backup.PriorSessionID, backup.PriorWorkDir)
			}
			if _, err := testHandler.TaskService.StartTask(t.Context(), parseUUID(first.id)); err != nil {
				t.Fatal(err)
			}
			if _, err := testHandler.TaskService.CompleteTask(t.Context(), parseUUID(first.id), completeResult(t, "first reply"), "backup-session", "/tmp/backup-chat", "", false, "", ""); err != nil {
				t.Fatal(err)
			}
			f.recoverPrimary(t)
			second := f.send(t, "second turn", f.primary)
			primary := f.claim(t, second, f.primary, !tc.offlineAfterSend, "second turn")
			if !strings.Contains(primary.ChatMessage, "first turn") || !strings.Contains(primary.ChatMessage, "first reply") {
				t.Fatal("returning runtime did not receive the previous exchange")
			}
			if primary.PriorSessionID != "" || primary.PriorWorkDir != "" {
				t.Fatalf("primary inherited session=%q workdir=%q", primary.PriorSessionID, primary.PriorWorkDir)
			}
		})
	}
}

func TestTeamFallbackChatNativeQueue(t *testing.T) {
	for _, name := range []string{"single row", "disabled"} {
		t.Run(name, func(t *testing.T) {
			f := newFallbackChat(t, name == "single row")
			if name == "single row" {
				dbfx.Exec(t, "UPDATE team_agent_fallback SET rows=rows-1, version=version+1 WHERE agent_id=$1", f.agent)
			}
			task := f.send(t, "wait for primary", f.primary)
			if dbfx.Count(t, "SELECT count(*) FROM team_task_fallback WHERE task_id=$1", task.id) != 0 {
				t.Fatal("native chat unexpectedly enrolled in fallback")
			}
			f.recoverPrimary(t)
			got := f.claim(t, task, f.primary, false, "wait for primary")
			if got.PriorSessionID != "primary-session" || got.PriorWorkDir != "/tmp/primary-chat" {
				t.Fatalf("native resume session=%q workdir=%q", got.PriorSessionID, got.PriorWorkDir)
			}
		})
	}
}

func TestTeamFallbackChatConsecutiveBackupTurns(t *testing.T) {
	f := newFallbackChat(t, true)
	first := f.send(t, "first message", f.backup)
	f.claim(t, first, f.backup, true, "first message")
	id := parseUUID(first.id)
	if _, err := testHandler.TaskService.StartTask(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if _, err := testHandler.TaskService.CompleteTask(t.Context(), id, completeResult(t, "first response"), "backup-session", "/tmp/backup-chat", "", false, "", ""); err != nil {
		t.Fatal(err)
	}
	next := f.send(t, "next message", f.backup)
	got := f.claim(t, next, f.backup, false, "next message")
	if got.PriorSessionID != "backup-session" || got.PriorWorkDir != "/tmp/backup-chat" || got.ChatMessage != "next message" {
		t.Fatal("consecutive turns on the same backup should resume without repeating history")
	}
}
