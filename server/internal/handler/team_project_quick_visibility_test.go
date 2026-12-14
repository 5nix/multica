package handler

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/inbox"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/agent"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestTeamProjectQuickCreateOutputRevocation(t *testing.T) {
	testQuickCreateRevocation(t, "target issue", "after completion")
}

func TestTeamProjectQuickCreateAttachmentRevocation(t *testing.T) {
	for _, source := range []string{"issue", "comment"} {
		for _, when := range []string{"missing input", "owner excluded", "before claim", "before start", "after completion", "after moving issue", "deleted during run", "deleted after revocation", "visible peer stop"} {
			t.Run(source+"/"+when, func(t *testing.T) {
				testQuickCreateRevocation(t, source, when)
			})
		}
	}
}

func testQuickCreateRevocation(t *testing.T, source, when string) {
	t.Helper()
	f := newFallbackChat(t, true)
	f.capabilities = "task-scoped-repos-v1"
	user := uuidToString(f.member.UserID)
	project := dbfx.Project(t, "Review drafts", testutil.Cols{"visibility": projectaccess.VisibilityPrivate})
	addProjectMemberRow(t, project, testUserID)
	addProjectMemberRow(t, project, user)
	dbfx.Exec(t, "UPDATE agent_runtime SET metadata=jsonb_build_object('cli_version',$1::text) WHERE id IN ($2,$3)", agent.MinQuickCreateFieldsCLIVersion, f.primary.RuntimeID, f.backup.RuntimeID)
	parentProject := dbfx.Project(t, "Parent drafts", testutil.Cols{"visibility": projectaccess.VisibilityPrivate})
	addProjectMemberRow(t, parentProject, testUserID)
	addProjectMemberRow(t, parentProject, user)
	parent := dbfx.Issue(t, "Parent", testutil.Cols{"project_id": parentProject})
	attachmentProject := project
	if source != "target issue" {
		attachmentProject = dbfx.Project(t, "Source notes", testutil.Cols{"visibility": projectaccess.VisibilityPrivate})
		if when != "owner excluded" {
			addProjectMemberRow(t, attachmentProject, testUserID)
		}
		addProjectMemberRow(t, attachmentProject, user)
	}
	issue := dbfx.Issue(t, "Reference notes", testutil.Cols{"project_id": attachmentProject})
	const notes = "Synthetic project notes"
	file := seedPreviewAttachment(t, useThumbnailTestStorage(t), "review/notes.txt", "notes.txt", "text/plain", []byte(notes))
	if source != "comment" {
		dbfx.Exec(t, "UPDATE attachment SET issue_id=$2 WHERE id=$1", file, issue)
	} else {
		comment := dbfx.Comment(t, issue, "Review these notes")
		dbfx.Exec(t, "UPDATE attachment SET comment_id=$2 WHERE id=$1", file, comment)
	}
	request := func(method, path string, body any) *http.Request {
		r := newRequestAs(user, method, path, body)
		return r.WithContext(middleware.SetMemberContext(r.Context(), testWorkspaceID, f.member))
	}
	dbfx.Cleanup(t, "DELETE FROM agent_task_queue WHERE agent_id=$1", f.agent)
	var accepted QuickCreateIssueResponse
	create := request(http.MethodPost, "/api/issues/quick-create", QuickCreateIssueRequest{
		AgentID: f.agent, ProjectID: project, Prompt: "Draft a follow-up from the notes", ParentIssueID: parent, AttachmentIDs: []string{file},
	})
	if when == "missing input" {
		dbfx.Exec(t, "DELETE FROM attachment WHERE id=$1", file)
	}
	if when == "owner excluded" || when == "missing input" {
		testutil.Call(t, testHandler.QuickCreateIssue, create).Want(http.StatusForbidden)
		if dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE agent_id=$1", f.agent) != 0 {
			t.Fatal("unavailable attachment entered the queue")
		}
		return
	}
	testutil.Call(t, testHandler.QuickCreateIssue, create).Want(http.StatusAccepted).JSON(&accepted)
	id := accepted.TaskID
	dbfx.Cleanup(t, "DELETE FROM task_message WHERE task_id=$1", id)
	dbfx.Cleanup(t, "DELETE FROM inbox_item WHERE workspace_id=$1 AND recipient_id=$2 AND details->>'task_id'=$3", testWorkspaceID, user, id)
	revoke := func(t *testing.T, target string) {
		t.Helper()
		remove := newRequest(http.MethodDelete, "/api/projects/"+target+"/members/"+user, nil)
		testutil.Call(t, testHandler.RemoveProjectMember, withURLParams(remove, "id", target, "userId", user)).Want(http.StatusNoContent)
	}
	if when == "before claim" {
		revoke(t, attachmentProject)
		resp := decodeBatchClaim(t, postBatchClaimWithCapabilities(t, testWorkspaceID, []string{f.backup.RuntimeID}, 1, f.capabilities))
		if len(resp.Tasks) != 0 || dbfx.Count(t, "SELECT count(*) FROM task_token WHERE task_id=$1", id) != 0 {
			t.Fatal("backup received a task or token after attachment access was revoked")
		}
		return
	}
	task := nativeFallbackTask{id: id}
	claim := f.deliver(t, task, f.backup, true)
	if claim.InitiatorID != user || claim.AccountableUserID != user || claim.ProjectID != project || claim.DispatchedAt == nil || len(claim.QuickCreateAttachmentIDs) != 1 || claim.QuickCreateAttachmentIDs[0] != file {
		t.Fatal("backup did not receive the requester's project and attachment")
	}
	if when == "before start" {
		revoke(t, attachmentProject)
		req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+id+"/start", map[string]string{"runtime_id": claim.RuntimeID, "dispatched_at": *claim.DispatchedAt})
		testutil.Call(t, testHandler.StartTask, withURLParam(req, "taskId", id)).Want(http.StatusConflict)
		if dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE id=$1 AND started_at IS NULL AND status='failed'", id) != 1 ||
			dbfx.Count(t, "SELECT count(*) FROM task_token WHERE task_id=$1", id) != 0 ||
			dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE retry_of_task_id=$1", id) != 0 {
			t.Fatal("revoked attachment claim was not retired")
		}
		return
	}
	startGenerationTask(t, task, claim.RuntimeID, *claim.DispatchedAt)
	const logLine = "Read synthetic project notes"
	const output = "Draft rejected due to synthetic project finding"
	report := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+id+"/messages", TaskMessageBatchRequest{Messages: []TaskMessageRequest{{Seq: 1, Type: "text", Content: logLine}}})
	testutil.Call(t, testHandler.ReportTaskMessages, withURLParam(report, "taskId", id)).Want(http.StatusOK)
	if when == "visible peer stop" {
		dbfx.Exec(t, "DELETE FROM attachment WHERE id=$1", file)
		stop := withChatTestWorkspaceCtx(t, newRequest(http.MethodPost, "/api/tasks/"+id+"/cancel", nil))
		var result AgentTaskResponse
		testutil.Call(t, testHandler.CancelTaskByUser, withURLParam(stop, "taskId", id)).Want(http.StatusOK).JSON(&result)
		if result.Restricted || result.ID != id || result.Status != "cancelled" {
			t.Fatal("a member with full visibility lost ordinary cancellation")
		}
		return
	}
	if when == "deleted during run" || when == "deleted after revocation" {
		dbfx.Project(t, "Other private project", testutil.Cols{"visibility": projectaccess.VisibilityPrivate})
		if when == "deleted after revocation" {
			revoke(t, attachmentProject)
		}
		dbfx.Exec(t, "DELETE FROM attachment WHERE id=$1", file)
		stop := withURLParam(request(http.MethodPost, "/api/tasks/"+id+"/cancel", nil), "taskId", id)
		res := testutil.Call(t, testHandler.CancelTaskByUser, stop)
		if when == "deleted after revocation" {
			res.Want(http.StatusNotFound)
			if taskStatus(t, id) != "running" {
				t.Fatal("revoked user could still stop the run")
			}
			return
		}
		var result AgentTaskResponse
		res.Want(http.StatusOK).JSON(&result)
		if !result.Restricted || result.ID != id || result.Status != "cancelled" || taskStatus(t, id) != "cancelled" ||
			strings.Contains(res.Body.String(), logLine) || strings.Contains(res.Body.String(), file) {
			t.Fatal("requester must be able to stop without seeing restricted output")
		}
		return
	}
	complete := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+id+"/complete", map[string]string{"output": output, "runtime_id": claim.RuntimeID, "dispatched_at": *claim.DispatchedAt})
	testutil.Call(t, testHandler.CompleteTask, withURLParam(complete, "taskId", id)).Want(http.StatusOK)

	var notification string
	dbfx.QueryRow(t, `SELECT id FROM inbox_item WHERE workspace_id=$1 AND recipient_id=$2 AND details->>'task_id'=$3`, testWorkspaceID, user, id).Scan(&notification)
	checkNotice := func(t *testing.T, visible bool) {
		t.Helper()
		bus := events.New()
		published := false
		bus.SubscribeAll(func(e events.Event) { published = true })
		details, err := json.Marshal(map[string]string{"task_id": id, "original_prompt": "Draft a follow-up from the notes"})
		if err != nil {
			t.Fatal(err)
		}
		notice, inserted, err := inbox.Deliver(t.Context(), testHandler.Queries, bus, inbox.Notification{Params: db.CreateInboxItemParams{
			WorkspaceID: parseUUID(testWorkspaceID), RecipientType: "member", RecipientID: parseUUID(user), Type: "quick_create_unconfirmed", Severity: "action_required",
			Title: "Check issue creation", ActorType: pgtype.Text{String: "agent", Valid: true}, ActorID: parseUUID(f.agent), Details: details,
		}})
		if err != nil || inserted != visible || published != visible {
			t.Fatalf("delivery inserted=%v published=%v err=%v, want visible=%v", inserted, published, err, visible)
		}
		if inserted {
			dbfx.Exec(t, "UPDATE inbox_item SET archived=true WHERE id=$1", notice.ID)
		}
	}
	if when == "after moving issue" {
		dbfx.Exec(t, "UPDATE issue SET project_id=$2 WHERE id=$1", issue, project)
	}
	phases := []string{"member", "revoked", "parent revoked"}
	if attachmentProject != project {
		phases = []string{"member", "attachment revoked"}
	}
	for _, phase := range phases {
		t.Run(phase, func(t *testing.T) {
			revoked := phase != "member"
			want := http.StatusOK
			var target string
			if revoked {
				target = project
				if phase == "attachment revoked" {
					target = attachmentProject
				}
				if phase == "parent revoked" {
					addProjectMemberRow(t, project, user)
					target = parentProject
				}
				revoke(t, target)
				want = http.StatusNotFound
			}
			history := withURLParam(request(http.MethodGet, "/api/agents/"+f.agent+"/tasks", nil), "id", f.agent)
			var runs []AgentTaskResponse
			testutil.Call(t, testHandler.ListAgentTasks, history).Want(http.StatusOK).JSON(&runs)
			if len(runs) != 1 || runs[0].ID != id || runs[0].Status != "completed" || runs[0].Restricted != revoked {
				t.Error("unexpected run history for the backup task")
			} else if revoked {
				if runs[0].Result != nil {
					t.Error("revoked requester can still read the result")
				}
			} else if result, ok := runs[0].Result.(map[string]any); !ok || result["output"] != output {
				t.Error("missing backup output in history")
			}
			messages := withURLParam(request(http.MethodGet, "/api/tasks/"+id+"/messages", nil), "taskId", id)
			transcript := testutil.Call(t, testHandler.ListTaskMessagesByUser, messages)
			if transcript.Code != want || strings.Contains(transcript.Body.String(), logLine) == revoked {
				t.Errorf("unexpected transcript visibility, HTTP %d", transcript.Code)
			}
			preview := withURLParam(request(http.MethodGet, "/api/attachments/"+file+"/content", nil), "id", file)
			content := testutil.Call(t, testHandler.GetAttachmentContent, preview)
			attachmentStatus := http.StatusOK
			if target == attachmentProject && when != "after moving issue" {
				attachmentStatus = http.StatusNotFound
			}
			if content.Code != attachmentStatus || strings.Contains(content.Body.String(), notes) != (attachmentStatus == http.StatusOK) {
				t.Errorf("unexpected attachment visibility, HTTP %d", content.Code)
			}
			t.Run("notification delivery", func(t *testing.T) { checkNotice(t, !revoked) })
			for _, read := range []http.HandlerFunc{testHandler.ListArchivedInbox, testHandler.ListArchivedInboxPage} {
				page := testutil.Call(t, read, request(http.MethodGet, "/api/inbox/archived", nil)).Want(http.StatusOK)
				if strings.Contains(page.Body.String(), id) == revoked {
					t.Error("unexpected visibility of archived unconfirmed outcome")
				}
			}
			var unread map[string]int
			testutil.Call(t, testHandler.CountUnreadInbox, request(http.MethodGet, "/api/inbox/unread-count", nil)).Want(http.StatusOK).JSON(&unread)
			expectedCount := 1
			if revoked {
				expectedCount = 0
			}
			if unread["count"] != expectedCount {
				t.Errorf("unexpected unread count %d", unread["count"])
			}
			inbox := testutil.Call(t, testHandler.ListInbox, request(http.MethodGet, "/api/inbox", nil)).Want(http.StatusOK)
			if revoked {
				mark := withURLParam(request(http.MethodPut, "/api/inbox/"+notification+"/read", nil), "id", notification)
				testutil.Call(t, testHandler.MarkInboxRead, mark).Want(http.StatusNotFound)
				if strings.Contains(inbox.Body.String(), output) || strings.Contains(inbox.Body.String(), id) {
					t.Error("revoked requester can still read project output in the inbox")
				}
				return
			}
			var items []InboxItemResponse
			inbox.JSON(&items)
			for _, item := range items {
				if item.Type == "quick_create_failed" && item.RecipientID == user && item.IssueID == nil && strings.Contains(string(item.Details), id) && item.Body != nil && *item.Body == output {
					return
				}
			}
			t.Error("requester did not receive the failure reason for this task")
		})
	}
}
