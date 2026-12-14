package handler

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/teamfallback"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestTeamProjectClaimedReply(t *testing.T) {
	t.Run("complete", func(t *testing.T) { testTeamProjectClaimedReply(t, false, false) })
	t.Run("quota advance", func(t *testing.T) { testTeamProjectClaimedReply(t, true, false) })
	t.Run("edit earlier comment", func(t *testing.T) { testTeamProjectClaimedReply(t, false, true) })
	t.Run("edit before quota advance", func(t *testing.T) { testTeamProjectClaimedReply(t, true, true) })
}

func testTeamProjectClaimedReply(t *testing.T, advance, edit bool) {
	f := newNativeFallback(t, true)
	f.useTrae(t, &f.primary)
	if advance {
		f.backup.Model = "opus"
		next := teamfallback.Row{RuntimeID: f.backup.RuntimeID, Model: "sonnet", ThinkingLevel: "medium"}
		dbfx.Exec(t, "UPDATE team_agent_fallback SET rows=$3 WHERE workspace_id=$1 AND agent_id=$2", testWorkspaceID, f.agent, []teamfallback.Row{f.primary, f.backup, next})
	}
	f.recoverPrimary(t)
	dbfx.Exec(t, "UPDATE agent SET visibility='workspace', permission_mode='public_to' WHERE id=$1", f.agent)
	dbfx.Exec(t, "INSERT INTO agent_invocation_target(agent_id,target_type,target_id) VALUES ($1,'workspace',$2)", f.agent, testWorkspaceID)
	dbfx.Cleanup(t, "DELETE FROM agent_invocation_target WHERE agent_id=$1", f.agent)
	requester, _ := createEphemeralMember(t, testWorkspaceID, "draft-requester", "member")
	reviewer, _ := createEphemeralMember(t, testWorkspaceID, "draft-reviewer", "member")
	project := dbfx.Project(t, "Shared release")
	linkBoardRepository(t, project)
	issue := createIssueForTest(t, map[string]any{"title": "Release checklist", "status": "todo", "project_id": project})
	dbfx.Cleanup(t, "DELETE FROM comment WHERE issue_id=$1", issue.ID)
	dbfx.Cleanup(t, "DELETE FROM agent_task_queue WHERE issue_id=$1", issue.ID)
	dbfx.Cleanup(t, "DELETE FROM task_token WHERE workspace_id=$1 AND agent_id=$2", testWorkspaceID, f.agent)
	post := func(author, parent, text string) CommentResponse {
		t.Helper()
		body := map[string]string{"content": agentMention("Agent", f.agent) + " " + text}
		if parent != "" {
			body["parent_id"] = parent
		}
		req := newRequestAs(author, http.MethodPost, "/api/issues/"+issue.ID+"/comments", body)
		var c CommentResponse
		testutil.Call(t, testHandler.CreateComment, withURLParam(req, "id", issue.ID)).Want(http.StatusCreated).JSON(&c)
		if c.AuthorID != author || c.AuthorType != "member" || len(c.TriggerOutcomes) != 1 || c.TriggerOutcomes[0].TargetID != f.agent {
			t.Fatalf("unexpected mention by %s: %+v", c.AuthorID, c.TriggerOutcomes)
		}
		return c
	}
	var earlier CommentResponse
	if edit {
		req := newRequestAs(reviewer, http.MethodPost, "/api/issues/"+issue.ID+"/comments", map[string]string{"content": "Release checklist discussion"})
		testutil.Call(t, testHandler.CreateComment, withURLParam(req, "id", issue.ID)).Want(http.StatusCreated).JSON(&earlier)
		if taskCountFor(t, issue.ID, f.agent) != 0 {
			t.Fatal("opening the discussion started work")
		}
	}
	root := post(requester, earlier.ID, "Draft the release notes")
	first := claimProjectWork(t, f.primary.RuntimeID, true)
	if first == nil || first.DispatchedAt == nil || !first.ProjectHandoff.Valid() || first.TriggerCommentID == nil || *first.TriggerCommentID != root.ID {
		t.Fatal("missing initial project mention")
	}
	report := startTraeDisconnect(t, *first, testUserID)
	draft := first.ProjectHandoff
	draft.Files = []protocol.ProjectEdit{{Path: "draft.md", Created: true, Content: []byte("Release draft")}}
	report.ExecutionRelease.ProjectHandoff = draft
	report.ExecutionRelease.ProjectEditDigest = draft.Digest()
	fail := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+first.ID+"/fail", report)
	testutil.Call(t, testHandler.FailTask, withURLParam(fail, "taskId", first.ID)).Want(http.StatusOK)
	dbfx.Exec(t, "UPDATE agent_runtime SET status='offline',last_seen_at=now()-interval '1 hour' WHERE id=$1", f.primary.RuntimeID)
	dbfx.Exec(t, "UPDATE agent_task_queue SET fire_at=now()-interval '1 second' WHERE retry_of_task_id=$1 AND status='deferred'", first.ID)
	retry := claimProjectWork(t, f.backup.RuntimeID, true)
	if retry == nil || retry.RuntimeID != f.backup.RuntimeID || retry.DispatchedAt == nil || retry.ProjectHandoffDigest != draft.Digest() ||
		!slices.Contains(retry.DeliveredCommentIDs, root.ID) || taskStatus(t, retry.ID) != "dispatched" {
		t.Fatal("backup did not claim the original draft and mention")
	}

	const extra = "Include rollback instructions"
	var reply CommentResponse
	if edit {
		req := newRequestAs(reviewer, http.MethodPut, "/api/comments/"+earlier.ID, map[string]any{
			"content": agentMention("Agent", f.agent) + " " + extra, "expected_revision": earlier.Revision,
		})
		testutil.Call(t, testHandler.UpdateComment, withURLParam(req, "commentId", earlier.ID)).Want(http.StatusOK).JSON(&reply)
		if reply.ID != earlier.ID || reply.AuthorID != reviewer || len(reply.TriggerOutcomes) != 1 {
			t.Fatalf("unexpected response to edited mention: %+v", reply.TriggerOutcomes)
		}
	} else {
		reply = post(reviewer, root.ID, extra)
	}
	if outcome := reply.TriggerOutcomes[0]; outcome.Status != DispatchDeferred || outcome.ReasonCode != ReasonDeferred || len(reply.Supplements) != 0 {
		t.Fatalf("expected a deferred mention without steering, got %+v and %d supplements", outcome, len(reply.Supplements))
	}
	if taskCountFor(t, issue.ID, f.agent) != 2 || dbfx.Count(t, `SELECT count(*) FROM agent_task_queue
		WHERE id=$1 AND retry_of_task_id=$2 AND status='dispatched' AND trigger_comment_id=$3
		AND originator_user_id=$4 AND accountable_user_id=$4 AND NOT ($5=ANY(delivered_comment_ids))`,
		retry.ID, first.ID, root.ID, requester, reply.ID) != 1 {
		t.Fatal("reply changed the claimed task, was marked delivered, or queued extra work")
	}
	attempts := 2
	if advance {
		if retry.Agent == nil || retry.Agent.Model != "opus" {
			t.Fatal("expected the first backup model before quota changed")
		}
		withdrawn := post(reviewer, root.ID, "Also include the old schedule")
		if withdrawn.TriggerOutcomes[0].Status != DispatchDeferred {
			t.Fatal("second mention was not deferred")
		}
		remove := newRequestAs(reviewer, http.MethodDelete, "/api/comments/"+withdrawn.ID, nil)
		testutil.Call(t, testHandler.DeleteComment, withURLParam(remove, "commentId", withdrawn.ID)).Want(http.StatusNoContent)
		now := time.Now().UTC()
		snapshot := map[string]any{"source": "native", "observed_at": now, "windows": []map[string]string{{"kind": "weekly_opus", "status": "rejected"}}}
		dbfx.Exec(t, "INSERT INTO runtime_rate_limit(runtime_id,workspace_id,snapshot,observed_at) VALUES ($1,$2,$3,$4)", retry.RuntimeID, testWorkspaceID, snapshot, now)
		dbfx.Cleanup(t, "DELETE FROM runtime_rate_limit WHERE runtime_id=$1", retry.RuntimeID)
		req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+retry.ID+"/start", map[string]any{"runtime_id": retry.RuntimeID, "dispatched_at": *retry.DispatchedAt, "capabilities": []string{protocol.DaemonCapabilityProjectHandoffV2}})
		testutil.Call(t, testHandler.StartTask, withURLParam(req, "taskId", retry.ID)).Want(http.StatusConflict)
		retry = claimProjectWork(t, f.backup.RuntimeID, true)
		if retry == nil || retry.DispatchedAt == nil {
			t.Fatal("changed model did not receive the next delivery")
		}
		if retry.Agent == nil || retry.Agent.Model != "sonnet" || retry.ProjectHandoffDigest != draft.Digest() || slices.Contains(retry.DeliveredCommentIDs, reply.ID) {
			t.Fatal("changed model lost the draft or took the independent request")
		}
		if dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE id=$1 AND trigger_comment_id=$2
			AND originator_user_id=$3 AND accountable_user_id=$3`, retry.ID, root.ID, requester) != 1 {
			t.Fatal("model change replaced the original request or its author")
		}
		attempts++
	}
	f.recoverPrimary(t)
	start := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+retry.ID+"/start", map[string]any{
		"runtime_id": retry.RuntimeID, "dispatched_at": *retry.DispatchedAt, "capabilities": []string{protocol.DaemonCapabilityProjectHandoffV2},
	})
	var ack AgentTaskResponse
	testutil.Call(t, testHandler.StartTask, withURLParam(start, "taskId", retry.ID)).Want(http.StatusOK).JSON(&ack)
	if ack.ProjectHandoff == nil || ack.ProjectHandoff.Digest() != draft.Digest() || taskCountFor(t, issue.ID, f.agent) != attempts {
		t.Fatal("backup start lost the draft or scheduled the deferred reply too early")
	}
	complete := func(task *AgentTaskResponse) {
		t.Helper()
		req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+task.ID+"/complete", map[string]string{
			"runtime_id": task.RuntimeID, "dispatched_at": *task.DispatchedAt, "output": "Done",
		})
		testutil.Call(t, testHandler.CompleteTask, withURLParam(req, "taskId", task.ID)).Want(http.StatusOK)
		if taskStatus(t, task.ID) != "completed" {
			t.Fatalf("task %s did not complete", task.ID)
		}
	}
	complete(retry)
	if n := taskCountFor(t, issue.ID, f.agent); n != attempts+1 {
		t.Fatalf("got %d tasks after backup completion, want exactly one follow-up after the original work", n)
	}
	next := claimProjectWork(t, f.primary.RuntimeID, true)
	if next == nil || next.DispatchedAt == nil || next.RuntimeID != f.primary.RuntimeID || next.ProjectID != project || next.IssueID != issue.ID ||
		next.TriggerCommentID == nil || *next.TriggerCommentID != reply.ID || !strings.Contains(next.TriggerCommentContent, extra) ||
		!slices.Equal(next.DeliveredCommentIDs, []string{reply.ID}) || next.ProjectHandoffDigest != "" ||
		next.PriorSessionID != "" || next.PriorWorkDir != "" || !next.ProjectHandoff.Valid() {
		t.Fatal("primary did not receive the new requirement as an independent request")
	}
	if dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE id=$1 AND retry_of_task_id IS NULL
		AND originator_user_id=$2 AND accountable_user_id=$2`, next.ID, reviewer) != 1 {
		t.Fatal("follow-up was not attributed to the reviewer")
	}
	startGenerationTask(t, nativeFallbackTask{issue: issue.ID, id: next.ID}, next.RuntimeID, *next.DispatchedAt)
	complete(next)
	if n := taskCountFor(t, issue.ID, f.agent); n != attempts+1 {
		t.Fatalf("delivered reply triggered duplicate work: got %d tasks, want %d", n, attempts+1)
	}
}
