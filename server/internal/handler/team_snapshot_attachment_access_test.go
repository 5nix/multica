package handler

import (
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/agent"
)

func TestTeamSnapshotAttachmentAccess(t *testing.T) {
	for _, tc := range []struct {
		state, reader string
		wantRead      int
	}{
		{"pending", "outsider", http.StatusNotFound},
		{"pending", "capturer", http.StatusOK},
		{"pending", "revoked capturer", http.StatusNotFound},
		{"attached", "target only", http.StatusOK},
		{"attached", "source only", http.StatusNotFound},
		{"attached", "revoked target", http.StatusNotFound},
		{"abandoned", "capturer", http.StatusNotFound},
	} {
		t.Run(tc.state+"/"+tc.reader, func(t *testing.T) {
			f := newFallbackChat(t, true)
			user := uuidToString(f.member.UserID)
			dbfx.Exec(t, "UPDATE agent_runtime SET metadata=jsonb_build_object('cli_version',$1::text) WHERE id IN ($2,$3)", agent.MinQuickCreateFieldsCLIVersion, f.primary.RuntimeID, f.backup.RuntimeID)
			dbfx.Cleanup(t, "DELETE FROM agent_task_queue WHERE agent_id=$1", f.agent)
			source := dbfx.Project(t, "Source", testutil.Cols{"visibility": projectaccess.VisibilityPrivate})
			target := dbfx.Project(t, "Destination", testutil.Cols{"visibility": projectaccess.VisibilityPrivate})
			addProjectMemberRow(t, source, testUserID)
			addProjectMemberRow(t, target, testUserID)
			src := dbfx.Issue(t, "Source notes", testutil.Cols{"project_id": source})
			anchor := dbfx.Comment(t, src, "Capture these notes")
			capturer := testUserID
			switch tc.reader {
			case "revoked capturer", "capturer":
				capturer = user
				addProjectMemberRow(t, source, user)
			case "source only":
				addProjectMemberRow(t, source, user)
			case "target only", "revoked target":
				addProjectMemberRow(t, target, user)
			}

			store := useThumbnailTestStorage(t)
			mode := testHandler.cfg.AttachmentDownloadMode
			testHandler.cfg.AttachmentDownloadMode = string(attachmentDownloadModeProxy)
			t.Cleanup(func() { testHandler.cfg.AttachmentDownloadMode = mode })
			const notes = "Frozen synthetic notes"
			file := seedPreviewAttachment(t, store, "snapshot/notes.txt", "notes.txt", "text/plain", []byte(notes))
			snapshot := service.SourceContextSnapshot{
				Version: service.SourceContextVersion, CapturedByUserID: capturer, AnchorCommentID: anchor,
				SourceIssue: service.SourceContextIssueSnapshot{
					ID: src,
					Attachments: []service.SourceContextAttachment{{
						ID: file, OwnerType: "issue", OwnerID: src, Filename: "notes.txt",
						ContentType: "text/plain", SizeBytes: int64(len(notes)),
					}},
				},
			}
			cols := testutil.Cols{
				"id": testutil.Raw("gen_random_uuid()"), "workspace_id": testWorkspaceID,
				"source_issue_id": src, "anchor_comment_id": anchor, "captured_by_user_id": capturer,
				"snapshot_version": service.SourceContextVersion, "snapshot": snapshot,
				"capture_digest": "synthetic", "state": tc.state,
			}
			var dst, origin string
			switch tc.state {
			case "pending":
				origin = dbfx.Task(t, f.agent, testutil.Cols{
					"runtime_id": f.backup.RuntimeID, "status": "running",
					"initiator_user_id": capturer, "originator_user_id": capturer, "accountable_user_id": capturer,
				})
				cols["origin_task_id"] = origin
			case "attached":
				dst = dbfx.Issue(t, "Captured notes", testutil.Cols{"project_id": target})
				cols["issue_id"] = dst
				cols["attached_at"] = testutil.Raw("now()")
			}
			capture := dbfx.Insert(t, "issue_source_context", cols)
			dbfx.Exec(t, "UPDATE attachment SET source_context_id=$2,uploader_id=$3 WHERE id=$1", file, capture, capturer)
			if dbfx.Count(t, "SELECT count(*) FROM quick_create_attachment_scope WHERE workspace_id=$1 AND id=$2", testWorkspaceID, file) != 0 {
				t.Fatal("a legacy reference could treat a captured copy as an unbound upload")
			}
			if origin != "" {
				dbfx.Exec(t, "UPDATE agent_task_queue SET context=$2 WHERE id=$1", origin, service.QuickCreateContext{
					Type: service.QuickCreateContextType, WorkspaceID: testWorkspaceID,
					RequesterID: capturer, ParentIssueID: src, SourceContextID: capture,
				})
			}
			if tc.reader == "revoked capturer" {
				removeProjectMemberRow(t, source, user)
			}
			if tc.reader == "revoked target" {
				removeProjectMemberRow(t, target, user)
			}
			request := func(method, path string, body any) *http.Request {
				r := newRequestAs(user, method, path, body)
				return r.WithContext(middleware.SetMemberContext(r.Context(), testWorkspaceID, f.member))
			}
			if tc.state == "pending" && tc.reader != "capturer" || tc.reader == "target only" {
				r := withURLParam(request(http.MethodGet, "/api/issues/"+src, nil), "id", src)
				testutil.Call(t, testHandler.GetIssue, r).Want(http.StatusNotFound)
			}
			if dst != "" {
				r := withURLParam(request(http.MethodGet, "/api/issues/"+dst, nil), "id", dst)
				detail := testutil.Call(t, testHandler.GetIssue, r).Want(tc.wantRead)
				if strings.Contains(detail.Body.String(), file) != (tc.wantRead == http.StatusOK) {
					t.Fatal("target issue returned the wrong snapshot audience")
				}
			}
			for _, route := range []struct {
				suffix  string
				handler http.HandlerFunc
				bytes   bool
			}{
				{"/content", testHandler.GetAttachmentContent, true},
				{"/download", testHandler.DownloadAttachment, true},
				{"", testHandler.GetAttachmentByID, false},
				{"/download-metadata", testHandler.GetAttachmentForDownload, false},
			} {
				r := withURLParam(request(http.MethodGet, "/api/attachments/"+file+route.suffix, nil), "id", file)
				if strings.HasPrefix(route.suffix, "/download") {
					r.Header.Del("X-Workspace-ID")
				}
				got := testutil.Call(t, route.handler, r)
				body := got.Body.String()
				leaked := strings.Contains(body, notes) || strings.Contains(body, "notes.txt") || got.Header().Get("Location") != ""
				wrongBody := tc.wantRead == http.StatusOK && route.bytes && body != notes
				if got.Code != tc.wantRead || wrongBody || (tc.wantRead == http.StatusNotFound && leaked) {
					t.Errorf("attachment %q returned HTTP %d, want %d with matching content visibility", route.suffix, got.Code, tc.wantRead)
				}
			}
			if tc.state == "pending" && capturer == user {
				readAsTask := func(id string, want int) {
					t.Helper()
					r := withURLParam(newRequest(http.MethodGet, "/api/attachments/"+file+"/content", nil), "id", file)
					r.Header.Set("X-Task-ID", id)
					r.Header.Set("X-Agent-ID", f.agent)
					r.Header.Set("X-Actor-Source", "task_token")
					testutil.Call(t, testHandler.GetAttachmentContent, r).Want(want)
				}
				readAsTask(origin, tc.wantRead)
				readAsTask(capture, http.StatusNotFound)
				dbfx.Exec(t, "UPDATE agent_task_queue SET status='cancelled' WHERE id=$1", origin)
				readAsTask(origin, http.StatusNotFound)
			}
			create := request(http.MethodPost, "/api/issues/quick-create", QuickCreateIssueRequest{AgentID: f.agent, Prompt: "Draft a follow-up", AttachmentIDs: []string{file}})
			result := testutil.Call(t, testHandler.QuickCreateIssue, create).WantOneOf(http.StatusForbidden, http.StatusAccepted)
			queued := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE agent_id=$1 AND (context->'attachment_ids') ? $2`, f.agent, file)
			if queued != 0 {
				t.Errorf("captured copy entered %d ordinary quick create tasks (HTTP %d)", queued, result.Code)
			}
		})
	}
}
