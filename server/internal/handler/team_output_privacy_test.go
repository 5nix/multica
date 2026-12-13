package handler

import (
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestTeamOutputPrivacySharedChat(t *testing.T) {
	f := newFallbackChat(t, false)
	f.recoverPrimary(t)
	creator := uuidToString(f.member.UserID)
	author, _ := createEphemeralMember(t, testWorkspaceID, "source-author", "member")
	admin, _ := createEphemeralMember(t, testWorkspaceID, "chat-admin", "admin")
	other, _ := createEphemeralMember(t, testWorkspaceID, "other-creator", "member")
	dbfx.Exec(t, "UPDATE agent_runtime SET visibility='public' WHERE id=$1", f.primary.RuntimeID)
	dbfx.Exec(t, "UPDATE agent SET owner_id=$2 WHERE id=$1", f.agent, author)
	dbfx.ChatSession(t, f.agent, testutil.Cols{"creator_id": other, "explicitly_created_at": testutil.Raw("now()")})

	const prompt = "synthetic private prompt"
	needle := "chatoutput" + strings.ReplaceAll(f.session, "-", "")
	reply := needle + " synthetic private response"
	task := f.send(t, prompt, f.primary)
	f.claim(t, task, f.primary, false, prompt)
	bus := events.New()
	svc := service.NewTaskService(testHandler.Queries, testPool, testHandler.TaskService.Hub, bus)
	var done []events.Event
	bus.Subscribe(protocol.EventChatDone, func(e events.Event) { done = append(done, e) })
	if _, err := svc.StartTask(t.Context(), parseUUID(task.id)); err != nil {
		t.Fatal(err)
	}
	store := useThumbnailTestStorage(t)
	oldMode := testHandler.cfg.AttachmentDownloadMode
	testHandler.cfg.AttachmentDownloadMode = "proxy"
	t.Cleanup(func() { testHandler.cfg.AttachmentDownloadMode = oldMode })
	const body = "synthetic private file"
	file := seedPreviewAttachment(t, store, "chat/output.txt", "output.txt", "text/plain", []byte(body))
	dbfx.Exec(t, "UPDATE attachment SET uploader_type='agent',uploader_id=$2,chat_session_id=$3,task_id=$4 WHERE id=$1", file, f.agent, f.session, task.id)
	if _, err := svc.CompleteTask(t.Context(), parseUUID(task.id), completeResult(t, reply), "primary-session", "/tmp/primary-chat", "", false, "", ""); err != nil {
		t.Fatal(err)
	}
	t.Run("reply event and notification", func(t *testing.T) {
		if len(done) != 1 || done[0].ChatSessionOwnerID != creator || done[0].WorkspaceID != testWorkspaceID || done[0].ChatSessionID != f.session {
			t.Fatal("expected one reply scoped to the creator in this workspace")
		}
		payload, ok := done[0].Payload.(protocol.ChatDonePayload)
		if !ok || payload.TaskID != task.id || payload.Content != reply || payload.Notification == nil || payload.Notification.WorkspaceID != testWorkspaceID {
			t.Fatal("missing reply or notification")
		}
	})
	t.Run("workspace search", func(t *testing.T) {
		issue := createIssueForTest(t, map[string]any{"title": needle, "allow_duplicate": true})
		var doc DocResponse
		testutil.Call(t, testHandler.CreateDoc, newRequest(http.MethodPost, "/api/docs", map[string]any{"title": needle, "visibility": "workspace"})).Want(http.StatusCreated).JSON(&doc)
		dbfx.Cleanup(t, "DELETE FROM doc WHERE id=$1", doc.ID)
		dbfx.Cleanup(t, "DELETE FROM doc_version WHERE doc_id=$1", doc.ID)
		dbfx.Cleanup(t, "DELETE FROM doc_revision WHERE doc_id=$1", doc.ID)
		dbfx.Cleanup(t, "DELETE FROM doc_collab_state WHERE doc_id=$1", doc.ID)
		for _, tc := range []struct {
			path, id string
			search   http.HandlerFunc
		}{
			{"/api/issues/search", issue.ID, testHandler.SearchIssues},
			{"/api/docs/search", doc.ID, testHandler.SearchDocs},
		} {
			req := newRequestAs(other, http.MethodGet, tc.path+"?q="+needle, nil)
			text := testutil.Call(t, tc.search, req).Want(http.StatusOK).Text()
			if !strings.Contains(text, tc.id) || strings.Contains(text, f.session) || strings.Contains(text, "synthetic private response") || strings.Contains(text, file) {
				t.Errorf("%s should return public match without private chat content", tc.path)
			}
		}
	})
	for role, user := range map[string]string{
		"creator":                     creator,
		"agent author":                author,
		"runtime and workspace owner": testUserID,
		"admin":                       admin,
		"other creator":               other,
	} {
		t.Run(role, func(t *testing.T) {
			member, err := testHandler.Queries.GetMemberByUserAndWorkspace(t.Context(), db.GetMemberByUserAndWorkspaceParams{WorkspaceID: parseUUID(testWorkspaceID), UserID: parseUUID(user)})
			if err != nil {
				t.Fatal(err)
			}
			get := func(path, key, id string) *http.Request {
				req := newRequestAs(user, http.MethodGet, path, nil)
				req = req.WithContext(middleware.SetMemberContext(req.Context(), testWorkspaceID, member))
				return withURLParam(req, key, id)
			}
			own := user == creator
			for name, handler := range map[string]http.HandlerFunc{
				"agents/" + f.agent + "/tasks": testHandler.ListAgentTasks,
				"agent-task-snapshot":          testHandler.ListWorkspaceAgentTaskSnapshot,
				"chat-sessions?status=all":     testHandler.ListChatSessions,
			} {
				t.Run(name, func(t *testing.T) {
					resp := testutil.Call(t, handler, get("/api/"+name, "id", f.agent)).Want(200).Text()
					if strings.HasPrefix(name, "chat-sessions") {
						if strings.Contains(resp, f.session) != own {
							t.Error("wrong session list audience")
						}
					} else if !strings.Contains(resp, task.id) {
						t.Error("missing task presence")
					}
					if strings.Contains(resp, reply) != own || (!own && strings.Contains(resp, prompt)) {
						t.Error("wrong chat content audience")
					}
				})
			}
			for name, handler := range map[string]http.HandlerFunc{"messages": testHandler.ListChatMessages, "page": testHandler.ListChatMessagesPage} {
				t.Run(name, func(t *testing.T) {
					resp := testutil.Call(t, handler, get("/api/chat-sessions/"+f.session+"/"+name, "sessionId", f.session))
					if !own {
						resp.Want(403)
						return
					}
					text := resp.Want(200).Text()
					if !strings.Contains(text, reply) || !strings.Contains(text, prompt) || !strings.Contains(text, file) {
						t.Error("missing conversation or reply attachment")
					}
				})
			}
			for suffix, handler := range map[string]http.HandlerFunc{
				"":                   testHandler.GetAttachmentByID,
				"/download-metadata": testHandler.GetAttachmentForDownload,
				"/download":          testHandler.DownloadAttachment,
				"/content":           testHandler.GetAttachmentContent,
			} {
				t.Run("attachment"+suffix, func(t *testing.T) {
					req := get("/api/attachments/"+file+suffix, "id", file)
					if strings.HasPrefix(suffix, "/download") {
						req.Header.Del("X-Workspace-ID")
					}
					resp := testutil.Call(t, handler, req)
					if !own {
						resp.Want(404)
						return
					}
					text := resp.Want(200).Text()
					if suffix == "/download" || suffix == "/content" {
						if text != body {
							t.Error("wrong attachment content")
						}
					} else if !strings.Contains(text, file) {
						t.Error("missing attachment metadata")
					}
				})
			}
		})
	}
	t.Run("revoked access", func(t *testing.T) {
		dbfx.Exec(t, "UPDATE agent SET permission_mode='private', visibility='private' WHERE id=$1", f.agent)
		req := newRequestAs(creator, http.MethodGet, "/api/attachments/"+file+"/download", nil)
		testutil.Call(t, testHandler.DownloadAttachment, withURLParam(req, "id", file)).Want(http.StatusNotFound)
	})
}

func readChatTaskAttachment(t *testing.T, agent, task, file string, want int) {
	t.Helper()
	req := newRequestAs(testUserID, http.MethodGet, "/api/attachments/"+file, nil)
	req.Header.Set("X-Actor-Source", "task_token")
	req.Header.Set("X-Agent-ID", agent)
	req.Header.Set("X-Task-ID", task)
	testutil.Call(t, testHandler.GetAttachmentByID, withURLParam(req, "id", file)).Want(want)
}

func TestTeamOutputPrivacyChatTaskToken(t *testing.T) {
	f := newFallbackChat(t, false)
	useThumbnailTestStorage(t)
	own := seedRunningChatTask(t, f.agent, f.session)
	other := dbfx.ChatSession(t, f.agent, testutil.Cols{"creator_id": testUserID})
	foreign := seedRunningChatTask(t, f.agent, other)
	file := seedAgentChatAttachment(t, f.agent, f.session, own)
	readChatTaskAttachment(t, f.agent, own, file, 200)
	readChatTaskAttachment(t, f.agent, foreign, file, 404)
	readChatTaskAttachment(t, testUserID, own, file, 404)
	dbfx.Exec(t, "UPDATE agent_task_queue SET status='completed', completed_at=now() WHERE id=$1", own)
	readChatTaskAttachment(t, f.agent, own, file, 404)
}

func TestTeamOutputPrivacyIssueAttachmentBoundary(t *testing.T) {
	f := newFallbackChat(t, false)
	store := useThumbnailTestStorage(t)
	private := seedPreviewAttachment(t, store, "chat/draft.txt", "draft.txt", "text/plain", []byte("private"))
	dbfx.Exec(t, "UPDATE attachment SET chat_session_id=$2, uploader_id=$3 WHERE id=$1", private, f.session, f.member.UserID)
	regular := seedPreviewAttachment(t, store, "draft.txt", "draft.txt", "text/plain", []byte("ordinary"))
	issue := createIssueForTest(t, map[string]any{"title": "Attachment ownership", "allow_duplicate": true, "attachment_ids": []string{private, regular}})
	rows, err := testHandler.Queries.ListAttachmentsByIssue(t.Context(), db.ListAttachmentsByIssueParams{IssueID: parseUUID(issue.ID), WorkspaceID: parseUUID(testWorkspaceID)})
	if err != nil || len(rows) != 1 || uuidToString(rows[0].ID) != regular {
		t.Fatalf("expected only ordinary attachment, got %d rows, err=%v", len(rows), err)
	}
	var linked bool
	dbfx.QueryRow(t, "SELECT issue_id IS NOT NULL FROM attachment WHERE id=$1", private).Scan(&linked)
	if linked {
		t.Fatal("issue adopted a private draft")
	}
	req := uploadCancellationRequest(t, t.Context(), "mixed.txt")
	req.Header.Set("X-User-ID", uuidToString(f.member.UserID))
	req.URL.RawQuery = "issue_id=" + issue.ID + "&chat_session_id=" + f.session
	testutil.Call(t, testHandler.UploadFile, req).Want(http.StatusBadRequest)
}

func TestTeamOutputPrivacyChatAttachmentTurns(t *testing.T) {
	f, session, first := newFallbackQueueChat(t)
	store := useThumbnailTestStorage(t)
	draft := func(name string) string {
		t.Helper()
		id := seedPreviewAttachment(t, store, "chat/"+name, name, "text/plain", []byte(name))
		dbfx.Exec(t, "UPDATE attachment SET chat_session_id=$2 WHERE id=$1", id, session)
		return id
	}
	read := func(task, file string, want int) {
		t.Helper()
		readChatTaskAttachment(t, f.agent, task, file, want)
	}
	oldInput := draft("first.txt")
	dbfx.Exec(t, "UPDATE attachment SET chat_message_id=(SELECT id FROM chat_message WHERE task_id=$2 AND role='user') WHERE id=$1", oldInput, first.id)
	f.deliver(t, first, f.backup, false)
	if _, err := testHandler.TaskService.StartTask(t.Context(), parseUUID(first.id)); err != nil {
		t.Fatal(err)
	}
	oldOutput := seedAgentChatAttachment(t, f.agent, session, first.id)
	read(first.id, oldInput, 200)
	read(first.id, oldOutput, 200)
	if _, err := testHandler.TaskService.CompleteTask(t.Context(), parseUUID(first.id), completeResult(t, "first reply"), "backup-session", "/tmp/backup-chat", "", false, "", ""); err != nil {
		t.Fatal(err)
	}

	f.recoverPrimary(t)
	input := draft("second.txt")
	second := sendChatGuidance(t, session, map[string]any{"content": "second turn", "attachment_ids": []string{input}})
	f.deliver(t, nativeFallbackTask{id: second.TaskID}, f.primary, true)
	read(second.TaskID, input, 200)
	if _, err := testHandler.TaskService.StartTask(t.Context(), parseUUID(second.TaskID), service.TaskStartCapabilities{Supplement: true}); err != nil {
		t.Fatal(err)
	}
	output := seedAgentChatAttachment(t, f.agent, session, second.TaskID)
	guidance := draft("guidance.txt")
	sent := sendChatGuidance(t, session, map[string]any{"steer": true, "content": "more detail", "attachment_ids": []string{guidance}})
	if !sent.Steered || sent.TaskID != second.TaskID {
		t.Fatal("expected guidance on the running primary turn")
	}
	for _, file := range []string{input, output, guidance} {
		read(second.TaskID, file, 200)
		read(first.id, file, 404)
	}
	read(first.id, oldOutput, 404)
	read(second.TaskID, oldOutput, 404)
	read(second.TaskID, oldInput, 404)
	read(second.TaskID, draft("unsent.txt"), 404)
	history := draft("history.txt")
	message := dbfx.Insert(t, "chat_message", testutil.Cols{"chat_session_id": session, "role": "user", "content": "earlier context"})
	dbfx.Exec(t, "UPDATE attachment SET chat_message_id=$2 WHERE id=$1", history, message)
	read(second.TaskID, history, 404)
	other := dbfx.ChatSession(t, f.agent)
	dbfx.Exec(t, "UPDATE chat_message SET chat_session_id=$2 WHERE id=$1", second.MessageID, other)
	read(second.TaskID, input, 404)
	dbfx.Exec(t, "UPDATE chat_message SET chat_session_id=$2 WHERE id=$1", second.MessageID, session)
	read(second.TaskID, input, 200)
	dbfx.Exec(t, "UPDATE attachment SET uploader_id=$2 WHERE id=$1", output, testUserID)
	read(second.TaskID, output, 404)
	dbfx.Exec(t, "UPDATE agent_task_queue SET chat_input_task_id=$2 WHERE id=$1", second.TaskID, first.id)
	read(second.TaskID, oldInput, 404)
	read(second.TaskID, input, 404)
	dbfx.Exec(t, "UPDATE agent_task_queue SET chat_input_task_id=NULL WHERE id=$1", second.TaskID)
	read(second.TaskID, input, 404)
	dbfx.Exec(t, "UPDATE agent_task_queue SET chat_input_task_id=id, context='{\"chat_input_actor_type\":\"agent\"}' WHERE id=$1", second.TaskID)
	read(second.TaskID, input, 404)
}

func TestTeamOutputPrivacyChatAttachmentRetry(t *testing.T) {
	f, session, first := newFallbackQueueChat(t)
	store := useThumbnailTestStorage(t)
	input := seedPreviewAttachment(t, store, "chat/retry.txt", "retry.txt", "text/plain", []byte("input"))
	dbfx.Exec(t, "UPDATE attachment SET chat_session_id=$2, chat_message_id=(SELECT id FROM chat_message WHERE task_id=$3 AND role='user') WHERE id=$1", input, session, first.id)
	output := seedAgentChatAttachment(t, f.agent, session, first.id)
	dbfx.Exec(t, "UPDATE agent_task_queue SET status='failed', completed_at=now() WHERE id=$1", first.id)
	retry, err := testHandler.Queries.CreateRetryTask(t.Context(), db.CreateRetryTaskParams{ID: parseUUID(first.id)})
	if err != nil {
		t.Fatal(err)
	}
	dbfx.Exec(t, "UPDATE agent_task_queue SET status='running', started_at=now() WHERE id=$1", retry.ID)
	read := func(file string, want int) {
		t.Helper()
		readChatTaskAttachment(t, f.agent, uuidToString(retry.ID), file, want)
	}
	read(input, 200)
	read(output, 404)
	dbfx.Exec(t, "UPDATE agent_task_queue SET retry_of_task_id=NULL WHERE id=$1", retry.ID)
	read(input, 404)
}

func TestTeamOutputPrivacyLegacyDeletion(t *testing.T) {
	for _, mode := range []string{"comment", "issue", "issue_with_comment"} {
		t.Run(mode, func(t *testing.T) {
			f := newFallbackChat(t, false)
			issue := dbfx.Issue(t, "Attachment ownership")
			var comment string
			if mode != "issue" {
				comment = dbfx.Comment(t, issue, "legacy comment")
			}
			private := seedAttachmentURL(t, "chat/private", "private.txt", "text/plain", 4)
			ordinary := seedAttachmentURL(t, "issue/regular", "regular.txt", "text/plain", 4)
			dbfx.Exec(t, "UPDATE attachment SET issue_id=$1, comment_id=NULLIF($2::text, '')::uuid WHERE id IN ($3,$4)", issue, comment, private, ordinary)
			dbfx.Exec(t, "UPDATE attachment SET chat_session_id=$2, uploader_id=$3 WHERE id=$1", private, f.session, f.member.UserID)
			var urls []string
			if mode == "comment" {
				result, err := testHandler.deleteComment(t.Context(), parseUUID(comment), parseUUID(testWorkspaceID))
				if err != nil {
					t.Fatal(err)
				}
				urls = result.AttachmentURLs
			} else {
				entity, err := testHandler.Queries.GetIssueInWorkspace(t.Context(), db.GetIssueInWorkspaceParams{ID: parseUUID(issue), WorkspaceID: parseUUID(testWorkspaceID)})
				if err != nil {
					t.Fatal(err)
				}
				result, err := testHandler.deleteIssueAndCollectAttachmentURLs(t.Context(), entity, nil)
				if err != nil {
					t.Fatal(err)
				}
				urls = result.AttachmentURLs
			}
			if len(urls) != 1 || urls[0] != "issue/regular" {
				t.Errorf("unexpected cleanup list %v", urls)
			}
			var retained bool
			dbfx.QueryRow(t, "SELECT EXISTS (SELECT 1 FROM attachment WHERE id=$1 AND chat_session_id=$2 AND issue_id IS NULL AND comment_id IS NULL)", private, f.session).Scan(&retained)
			if !retained {
				t.Fatal("chat attachment lost during cleanup")
			}
		})
	}
}
