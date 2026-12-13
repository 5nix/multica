package handler

import (
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/teamfallback"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

type fallbackDocFixture struct {
	nativeFallbackFixture
	doc DocResponse
}

func newFallbackDoc(t *testing.T, enabled bool) fallbackDocFixture {
	t.Helper()
	f := fallbackDocFixture{newNativeFallback(t, enabled), createDocForTest(t)}
	dbfx.Exec(t, "UPDATE agent SET visibility='workspace', permission_mode='public_to' WHERE id=$1", f.agent)
	dbfx.Exec(t, "INSERT INTO agent_invocation_target(agent_id,target_type,target_id) VALUES ($1,'workspace',$2)", f.agent, testWorkspaceID)
	dbfx.Cleanup(t, "DELETE FROM agent_invocation_target WHERE agent_id=$1", f.agent)
	dbfx.Cleanup(t, "DELETE FROM doc_comment WHERE doc_id=$1", f.doc.ID)
	dbfx.Cleanup(t, "DELETE FROM agent_task_queue WHERE doc_id=$1", f.doc.ID)
	dbfx.Cleanup(t, "DELETE FROM task_token WHERE workspace_id=$1 AND agent_id=$2", testWorkspaceID, f.agent)
	return f
}

func (f fallbackDocFixture) post(t *testing.T, user, parent, content string) DocCommentResponse {
	t.Helper()
	member, err := testHandler.Queries.GetMemberByUserAndWorkspace(t.Context(), db.GetMemberByUserAndWorkspaceParams{
		UserID: parseUUID(user), WorkspaceID: parseUUID(testWorkspaceID),
	})
	if err != nil {
		t.Fatal(err)
	}
	body := map[string]string{"content": content}
	if parent == "" {
		body["content"] += " [@A](mention://agent/" + f.agent + ")"
		body["anchor_quote"] = "Original"
	} else {
		body["parent_id"] = parent
	}
	req := newRequestAs(user, http.MethodPost, "/api/docs/"+f.doc.ID+"/comments", body)
	req = req.WithContext(middleware.SetMemberContext(req.Context(), testWorkspaceID, member))
	var c DocCommentResponse
	testutil.Call(t, testHandler.CreateDocComment, withURLParam(req, "id", f.doc.ID)).Want(http.StatusCreated).JSON(&c)
	if c.AuthorID != user || c.Content != body["content"] {
		t.Fatalf("unexpected doc comment: %+v", c)
	}
	return c
}

func (f fallbackDocFixture) queued(t *testing.T, total int, thread string, c DocCommentResponse, row teamfallback.Row) string {
	t.Helper()
	tasks := docTasksFor(t, f.doc.ID)
	if len(tasks) != total {
		t.Fatalf("want %d doc tasks, got %+v", total, tasks)
	}
	task := tasks[total-1]
	if task.Status != "queued" || task.AgentID != f.agent || task.ThreadID != thread || task.CommentID != c.ID || task.Originator != c.AuthorID {
		t.Fatalf("unexpected queued task %+v for comment %s by %s", task, c.ID, c.AuthorID)
	}
	if dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE id=$1 AND runtime_id=$2
		AND accountable_user_id=$3 AND trigger_evidence_ref_id=$4 AND trigger_summary=$5`,
		task.ID, row.RuntimeID, c.AuthorID, c.ID, c.Content) != 1 {
		t.Fatalf("task %s lost runtime %s or attribution for comment %s", task.ID, row.RuntimeID, c.ID)
	}
	return task.ID
}

func (f fallbackDocFixture) claim(t *testing.T, id, thread string, c DocCommentResponse, row teamfallback.Row) AgentTaskResponse {
	t.Helper()
	req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/runtimes/"+row.RuntimeID+"/tasks/claim", nil)
	req.Header.Set("X-Client-Capabilities", protocol.DaemonCapabilityDocCommentV1)
	var resp struct {
		Task *AgentTaskResponse `json:"task"`
	}
	testutil.Call(t, testHandler.ClaimTaskByRuntime, withURLParam(req, "runtimeId", row.RuntimeID)).Want(http.StatusOK).JSON(&resp)
	got := resp.Task
	if got == nil || got.Agent == nil || got.AuthToken == "" {
		t.Fatal("missing doc task, agent or delivery token")
	}
	if got.ID != id || got.AgentID != f.agent || got.Agent.ID != f.agent || got.RuntimeID != row.RuntimeID ||
		got.Agent.Model != row.Model || got.Agent.ThinkingLevel != row.ThinkingLevel {
		t.Fatalf("unexpected delivery task=%s agent=%s runtime=%s model=%s thinking=%s, want task=%s row=%+v", got.ID, got.AgentID, got.RuntimeID, got.Agent.Model, got.Agent.ThinkingLevel, id, row)
	}
	if got.WorkspaceID != testWorkspaceID || got.DocID != f.doc.ID || got.DocTitle != f.doc.Title || got.DocThreadID != thread ||
		got.DocThreadQuote != "Original" || got.DocCommentID != c.ID || got.DocCommentContent != c.Content || got.DocCommentAuthorName == "" {
		t.Fatalf("unexpected discussion doc=%s thread=%s comment=%s content=%q", got.DocID, got.DocThreadID, got.DocCommentID, got.DocCommentContent)
	}
	return *got
}

func assertFreshFallbackDoc(t *testing.T, got AgentTaskResponse) {
	t.Helper()
	if got.PriorSessionID != "" || got.PriorWorkDir != "" || got.WorkDir != "" || got.RelativeWorkDir != "" ||
		got.DurableWorkDir != "" || got.RelativeDurableWorkDir != "" {
		t.Fatalf("doc task %s inherited a session or work directory on runtime %s", got.ID, got.RuntimeID)
	}
}

func TestTeamFallbackDocRecovery(t *testing.T) {
	f := newFallbackDoc(t, true)
	first, _ := createEphemeralMember(t, testWorkspaceID, "doc-first", "member")
	second, _ := createEphemeralMember(t, testWorkspaceID, "doc-second", "member")
	root := f.post(t, first, "", "Review this")
	id := f.queued(t, 1, root.ID, root, f.backup)
	f.recoverPrimary(t)
	reply := f.post(t, second, root.ID, "Include the introduction")
	if merged := f.queued(t, 1, root.ID, reply, f.backup); merged != id {
		t.Fatalf("follow-up replaced task %s with %s", id, merged)
	}
	if dbfx.Count(t, "SELECT count(*) FROM team_task_fallback WHERE task_id=$1 AND root_task_id=$1 AND version=1 AND row_index=1", id) != 1 {
		t.Fatal("merged discussion lost its backup route")
	}
	assertFreshFallbackDoc(t, f.claim(t, id, root.ID, reply, f.backup))
	dbfx.Exec(t, `UPDATE agent_task_queue SET status='completed', completed_at=now(),
		session_id='backup-session', work_dir='/tmp/backup-doc' WHERE id=$1`, id)
	next := f.post(t, first, root.ID, "Review the conclusion")
	nextID := f.queued(t, 2, root.ID, next, f.primary)
	assertFreshFallbackDoc(t, f.claim(t, nextID, root.ID, next, f.primary))
}

func TestTeamFallbackDocDisabled(t *testing.T) {
	f := newFallbackDoc(t, false)
	user, _ := createEphemeralMember(t, testWorkspaceID, "doc-native", "member")
	root := f.post(t, user, "", "Review this")
	id := f.queued(t, 1, root.ID, root, f.primary)
	if dbfx.Count(t, "SELECT count(*) FROM team_task_fallback WHERE task_id=$1", id) != 0 {
		t.Fatal("native doc run unexpectedly enrolled in fallback")
	}
	f.recoverPrimary(t)
	f.claim(t, id, root.ID, root, f.primary)
	dbfx.Exec(t, `UPDATE agent_task_queue SET status='completed', completed_at=now(),
		session_id='primary-session', work_dir='/tmp/primary-doc' WHERE id=$1`, id)
	reply := f.post(t, user, root.ID, "One more pass")
	next := f.queued(t, 2, root.ID, reply, f.primary)
	got := f.claim(t, next, root.ID, reply, f.primary)
	if got.PriorSessionID != "primary-session" || got.PriorWorkDir != "/tmp/primary-doc" {
		t.Fatalf("native resume session=%q workdir=%q", got.PriorSessionID, got.PriorWorkDir)
	}
}

func TestTeamFallbackDocPreflight(t *testing.T) {
	for _, followUp := range []bool{false, true} {
		name := "advance before start"
		if followUp {
			name = "queued reply already covers discussion"
		}
		t.Run(name, func(t *testing.T) {
			f := newFallbackDoc(t, true)
			f.recoverPrimary(t)
			root := f.post(t, testUserID, "", "Review once")
			id := f.queued(t, 1, root.ID, root, f.primary)
			f.claim(t, id, root.ID, root, f.primary)
			task := nativeFallbackTask{id: id}
			claim := nativeRelease(t, task)
			trigger := root
			if followUp {
				trigger = f.post(t, testUserID, root.ID, "Include the follow-up")
			}
			reportAdvanceQuota(t, task, testUserID, claim)
			rows := docTasksFor(t, f.doc.ID)
			if len(rows) != 2 || rows[0].Status != "failed" || rows[1].Status != "queued" || rows[1].CommentID != trigger.ID {
				t.Fatalf("expected one remaining discussion task: %+v", rows)
			}
			got := f.claim(t, rows[1].ID, root.ID, trigger, f.backup)
			if got.PriorSessionID != "" || got.PriorWorkDir != "" {
				t.Fatal("preflight handoff must not reuse a document session")
			}
		})
	}
}

func TestTeamFallbackDocPrivateScope(t *testing.T) {
	for _, when := range []string{"before enqueue", "before delivery", "before start"} {
		t.Run(when, func(t *testing.T) {
			f := newFallbackDoc(t, true)
			makePrivate := func() {
				dbfx.Exec(t, "UPDATE doc SET visibility='private', owner_id=$2 WHERE id=$1", f.doc.ID, testUserID)
			}
			want := f.backup
			if when == "before enqueue" {
				makePrivate()
				want = f.primary
			}
			root := f.post(t, testUserID, "", "Private scope")
			id := f.queued(t, 1, root.ID, root, want)
			switch when {
			case "before enqueue":
				if dbfx.Count(t, "SELECT count(*) FROM team_task_fallback WHERE task_id=$1", id) != 0 {
					t.Fatal("private discussion acquired a route")
				}
			case "before delivery":
				makePrivate()
				resp := postBatchClaimWithCapabilities(t, testWorkspaceID, []string{f.backup.RuntimeID}, 1, protocol.DaemonCapabilityDocCommentV1)
				if resp.Code != http.StatusOK || dbfx.Count(t, "SELECT count(*) FROM task_token WHERE task_id=$1", id) != 0 {
					t.Fatal("backup delivery was not refused after reclaim")
				}
			case "before start":
				f.claim(t, id, root.ID, root, f.backup)
				makePrivate()
				if _, err := testHandler.TaskService.StartTask(t.Context(), parseUUID(id)); err == nil {
					t.Fatal("backup started a newly private discussion")
				}
			}
			if rows := docTasksFor(t, f.doc.ID); len(rows) != 1 || rows[0].Status == "running" {
				t.Fatalf("unexpected private discussion execution: %+v", rows)
			}
		})
	}
}
