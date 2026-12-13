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

func TestTeamOutputPrivacyChatTaskToken(t *testing.T) {
	f := newFallbackChat(t, false)
	useThumbnailTestStorage(t)
	own := seedRunningChatTask(t, f.agent, f.session)
	other := dbfx.ChatSession(t, f.agent, testutil.Cols{"creator_id": testUserID})
	foreign := seedRunningChatTask(t, f.agent, other)
	file := seedAgentChatAttachment(t, f.agent, f.session, own)
	read := func(task string) *testutil.Response {
		req := newRequestAs(testUserID, http.MethodGet, "/api/attachments/"+file, nil)
		req.Header.Set("X-Actor-Source", "task_token")
		req.Header.Set("X-Agent-ID", f.agent)
		req.Header.Set("X-Task-ID", task)
		return testutil.Call(t, testHandler.GetAttachmentByID, withURLParam(req, "id", file))
	}
	read(own).Want(200)
	read(foreign).Want(404)
	dbfx.Exec(t, "UPDATE agent_task_queue SET status='completed', completed_at=now() WHERE id=$1", own)
	read(own).Want(404)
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
