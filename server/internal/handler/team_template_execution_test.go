package handler

import (
	"context"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/teamfiles"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestTeamTemplatePersonalExecution(t *testing.T) {
	x := personalChatFixture(t, true)
	h := testHandler
	f := x.chat
	user := uuidToString(f.member.UserID)
	ctx := context.WithValue(t.Context(), teamFileUserKey{}, user)
	if _, err := h.OpenPersonalRun(ctx, x.claim, x.permit()); err == nil {
		t.Fatal("native owner binding accepted a different user")
	}
	if _, err := h.OpenReviewedPersonalRun(ctx, x.claim, x.permit(), 2); err == nil {
		t.Fatal("unapproved version")
	}
	run, err := h.OpenReviewedPersonalRun(ctx, x.claim, x.permit(), 1)
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	snapshot, err := run.ReviewedTemplate(ctx)
	if err != nil || snapshot.Instance == "" || snapshot.Owner != user || snapshot.Source != f.agent || snapshot.Version != 1 || snapshot.Instructions != "Summarize selected input" || snapshot.Candidate != f.primary {
		t.Fatal(snapshot, err)
	}
	if snapshot.Instance == templateInstance(testWorkspaceID, testUserID, f.agent) {
		t.Fatal("shared personal instance")
	}
	file, err := h.TeamFiles.Upload(ctx, testWorkspaceID, teamfiles.Scope{Kind: teamfiles.Personal}, "input.txt", []byte("private input"))
	if err != nil {
		t.Fatal(err)
	}
	call := func(actor string, body any) *testutil.Response {
		req := withURLParam(teamRepoRequestAs(t, actor, "", "", body), "fileId", file.ID)
		chi.RouteContext(req.Context()).URLParams.Add("taskId", x.claim.Task)
		return testutil.Call(t, h.TeamFileTasks, req)
	}
	call(testUserID, nil).Want(404)
	var tasks struct{ Tasks []fileTaskOption }
	call(user, nil).Want(200).JSON(&tasks)
	if len(tasks.Tasks) != 1 || tasks.Tasks[0].ID != x.claim.Task {
		t.Fatal(tasks)
	}
	call(user, map[string]any{"expected_user_id": user, "selected": true, "version": tasks.Tasks[0].Version}).Want(204)
	if b, e := run.ReadFile(ctx, file.ID); e != nil || string(b) != "private input" {
		t.Fatal(e)
	}
	dbfx.Insert(t, "task_message", testutil.Cols{"task_id": x.claim.Task, "seq": 1, "type": "text", "content": "private reply"})
	transcript := func(actor string) *testutil.Response {
		req := withURLParam(newRequestAs(actor, http.MethodGet, "/api/tasks/"+x.claim.Task+"/messages", nil), "taskId", x.claim.Task)
		return testutil.Call(t, h.ListTaskMessagesByUser, req.WithContext(middleware.SetMemberContext(req.Context(), testWorkspaceID, db.Member{})))
	}
	var messages []protocol.TaskMessagePayload
	transcript(user).Want(200).JSON(&messages)
	if len(messages) != 1 || messages[0].Content != "private reply" {
		t.Fatal("missing private reply")
	}
	transcript(testUserID).Want(404)
	templateAPI(t, f, testUserID, map[string]any{"approved": false, "expected_user_id": testUserID, "version": 1}, 204)
	if b, e := run.ReadFile(ctx, file.ID); e == nil || len(b) > 0 {
		t.Fatal("retained access after withdrawal")
	}
	approveTemplate(t, f)
	if run.CheckAccess(ctx) == nil {
		t.Fatal("retired run revived")
	}
	if _, e := h.OpenReviewedPersonalRun(ctx, x.claim, x.permit(), 3); e == nil {
		t.Fatal("retroactively authorized previous task")
	}
}

func TestTeamTemplateRetiresOnChange(t *testing.T) {
	for _, tc := range []struct{ name, sql string }{
		{"content", "UPDATE agent SET instructions='changed' WHERE id=$1"},
		{"config", "UPDATE team_agent_fallback SET version=version+1 WHERE agent_id=$1"},
		{"sharing", "DELETE FROM agent_invocation_target WHERE agent_id=$1"},
		{"owner settings", "UPDATE agent SET custom_args='[\"--option\"]' WHERE id=$1"},
		{"runtime consent", "UPDATE agent_runtime SET visibility='private' WHERE id=(SELECT runtime_id FROM agent WHERE id=$1)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := personalChatFixture(t, true)
			r, err := testHandler.OpenReviewedPersonalRun(t.Context(), x.claim, x.permit(), 1)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			dbfx.Exec(t, tc.sql, x.chat.agent)
			if _, err := r.ReviewedTemplate(t.Context()); err == nil || !r.closed.Load() {
				t.Fatal("source change did not retire personal instance")
			}
		})
	}
}
