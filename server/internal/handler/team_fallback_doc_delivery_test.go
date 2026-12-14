package handler

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func newFallbackDocDelivery(t *testing.T) (db.AgentTaskQueue, *http.Request) {
	t.Helper()
	doc := createDocForTest(t)
	ctx := context.Background()
	t.Cleanup(func() {
		testPool.Exec(ctx, "DELETE FROM agent_task_queue WHERE doc_id = $1", doc.ID)
		testPool.Exec(ctx, "DELETE FROM doc_comment WHERE doc_id = $1", doc.ID)
	})
	agentID := createHandlerTestAgent(t, fmt.Sprintf("Doc delivery %d", time.Now().UnixNano()), nil)
	var root DocCommentResponse
	testutil.Call(t, testHandler.CreateDocComment, withURLParam(newRequest("POST", "/comments", map[string]any{
		"content": "Review [@A](mention://agent/" + agentID + ")", "anchor_quote": "Original",
	}), "id", doc.ID)).Want(http.StatusCreated).JSON(&root)
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed', completed_at = now(),
		session_id = 'old-session', work_dir = '/tmp/old-doc' WHERE doc_id = $1`, doc.ID)
	testutil.Call(t, testHandler.CreateDocComment, withURLParam(newRequest("POST", "/comments", map[string]any{
		"content": "Please check again", "parent_id": root.ID,
	}), "id", doc.ID)).Want(http.StatusCreated)
	rows := docTasksFor(t, doc.ID)
	if len(rows) != 2 {
		t.Fatalf("expected two doc runs, got %d", len(rows))
	}
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'dispatched', dispatched_at = now(),
		context = context || '{"team_fallback":true}'::jsonb WHERE id = $1`, rows[1].ID)
	task, err := testHandler.Queries.GetAgentTask(ctx, parseUUID(rows[1].ID))
	if err != nil {
		t.Fatal(err)
	}
	req := newRequest("POST", "/claim", nil)
	req.Header.Set("X-Client-Capabilities", protocol.DaemonCapabilityDocCommentV1)
	return task, req
}

func TestTeamFallbackDocDeliveryColdStart(t *testing.T) {
	task, req := newFallbackDocDelivery(t)
	for _, mode := range []string{"primary", "alternate", "retry"} {
		t.Run(mode, func(t *testing.T) {
			run := task
			if mode == "alternate" {
				run.RuntimeID = run.ID
			}
			if mode == "retry" {
				run.ForceFreshSession = true
				run.RetryOfTaskID = task.ID
			}
			run.WorkDir, run.DurableWorkDir = strToText("/tmp/previous"), strToText("/tmp/durable")
			resp := taskToResponse(run, testWorkspaceID)
			resp.PriorSessionID, resp.PriorWorkDir = "stale", "/tmp/stale"
			if failure := testHandler.applyDocCommentClaim(req, &run, &resp, uuidToString(run.RuntimeID), testWorkspaceID); failure != nil {
				t.Fatalf("delivery failed: %+v", failure)
			}
			if resp.DocTitle != "Runbook" || resp.DocThreadQuote != "Original" || resp.DocCommentContent != "Please check again" || resp.DocCommentAuthorName == "" {
				t.Fatal("missing native doc discussion")
			}
			if resp.PriorSessionID != "" || resp.PriorWorkDir != "" || resp.WorkDir != "" || resp.RelativeWorkDir != "" || resp.DurableWorkDir != "" || resp.RelativeDurableWorkDir != "" {
				t.Fatal("fallback inherited a session or directory")
			}
		})
	}
}

func TestTeamFallbackDocDeliveryRejectsChangedScope(t *testing.T) {
	for _, mode := range []string{"project", "issue", "workspace", "wrong-root", "private", "unsupported"} {
		t.Run(mode, func(t *testing.T) {
			task, req := newFallbackDocDelivery(t)
			ws := testWorkspaceID
			switch mode {
			case "project":
				task.Context = []byte(fmt.Sprintf(`{"type":"doc_comment","team_fallback":true,"workspace_id":%q,"project_id":%q}`, ws, uuidToString(task.ID)))
			case "issue":
				task.IssueID = task.ID
			case "workspace":
				ws = uuidToString(task.ID)
			case "wrong-root":
				task.DocThreadID = task.DocCommentID
			case "private":
				dbfx.Exec(t, "UPDATE doc SET visibility = 'private', owner_id = gen_random_uuid() WHERE id = $1", task.DocID)
			case "unsupported":
				req.Header.Del("X-Client-Capabilities")
			}
			resp := taskToResponse(task, testWorkspaceID)
			if failure := testHandler.applyDocCommentClaim(req, &task, &resp, uuidToString(task.RuntimeID), ws); failure == nil {
				t.Fatal("unexpected delivery")
			}
			if resp.DocTitle != "" || resp.DocCommentContent != "" {
				t.Fatal("rejected claim included discussion content")
			}
		})
	}
}
