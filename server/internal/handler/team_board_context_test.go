package handler

import (
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// A teammate can advance the same issue, including when the same agent has
// a separate private conversation. The issue determines the shared context.
func TestTeamBoardCommentContext(t *testing.T) {
	f := newPersonalFixture(t)
	ctx := t.Context()
	run, err := testHandler.OpenPersonalRun(ctx, f.claim, f.permit())
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	member, _ := createEphemeralMember(t, testWorkspaceID, "board-peer", "member")
	project := dbfx.Project(t, "Shared work")
	const repo = "https://github.com/example/project"
	dbfx.Insert(t, "project_resource", testutil.Cols{"project_id": project, "workspace_id": testWorkspaceID, "resource_type": "github_repo", "resource_ref": `{"url":"` + repo + `"}`, "position": 0})
	issue := createIssueForTest(t, map[string]any{"title": "Collaborate", "status": "todo", "project_id": project})
	agent := f.chat.agent
	dbfx.Cleanup(t, `DELETE FROM comment WHERE issue_id=$1`, issue.ID)
	dbfx.Cleanup(t, `DELETE FROM agent_task_queue WHERE issue_id=$1`, issue.ID)
	post := func(author, parent, turn string) CommentResponse {
		t.Helper()
		body := map[string]any{"content": agentMention("Agent", agent) + " continue work", "steer_task_ids": []string{turn}}
		if parent != "" {
			body["parent_id"] = parent
		}
		req := newRequestAs(author, http.MethodPost, "/api/issues/"+issue.ID+"/comments", body)
		var out CommentResponse
		testutil.Call(t, testHandler.CreateComment, withURLParam(req, "id", issue.ID)).Want(http.StatusCreated).JSON(&out)
		return out
	}
	dbfx.Exec(t, "UPDATE agent SET max_concurrent_tasks=2 WHERE id=$1", agent)
	first := post(member, "", f.claim.Task)
	if len(first.Supplements) != 0 || taskCountFor(t, issue.ID, agent) != 1 {
		t.Fatal("the comment should start work on the issue")
	}
	var task string
	dbfx.QueryRow(t, `SELECT id FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2 AND originator_user_id=$3 AND trigger_comment_id=$4 AND chat_session_id IS NULL`, issue.ID, agent, member, first.ID).Scan(&task)
	got := f.chat.deliver(t, nativeFallbackTask{issue: issue.ID, id: task}, f.chat.primary, false)
	if len(got.Repos) != 1 || got.Repos[0].URL != repo {
		t.Fatal("missing project repository on the shared task")
	}
	if _, err := testHandler.TaskService.StartTask(ctx, parseUUID(task)); err != nil {
		t.Fatal(err)
	}
	dbfx.Exec(t, `UPDATE agent_task_queue SET delivered_comment_ids=ARRAY[trigger_comment_id] WHERE id=$1`, task)
	dbfx.Exec(t, `INSERT INTO task_supplement_capability (task_id,workspace_id,issue_id,capability) VALUES ($1,$2,$3,$4) ON CONFLICT DO NOTHING`, task, testWorkspaceID, issue.ID, protocol.DaemonCapabilityTaskSupplementV1)
	dbfx.Cleanup(t, `DELETE FROM task_supplement_capability WHERE task_id=$1`, task)
	dbfx.Cleanup(t, `DELETE FROM task_supplement WHERE task_id=$1`, task)
	second := post(testUserID, first.ID, task)
	if len(second.Supplements) != 1 || second.Supplements[0].TaskID != task || taskCountFor(t, issue.ID, agent) != 1 {
		t.Fatal("the follow-up should reach the running issue task")
	}
	if _, err := run.validate(ctx); err != nil {
		t.Fatal("issue comments changed the private conversation", err)
	}
}
