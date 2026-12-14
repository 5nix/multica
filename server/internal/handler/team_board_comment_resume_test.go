package handler

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/daemon"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestTeamBoardCommentResume(t *testing.T) {
	for _, source := range []string{"mention", "assignment", "queued reply", "deferred reply"} {
		t.Run(source, func(t *testing.T) {
			f := newNativeFallback(t, true)
			f.useTrae(t, &f.primary)
			f.recoverPrimary(t)
			dbfx.Exec(t, "UPDATE agent SET visibility='workspace', permission_mode='public_to' WHERE id=$1", f.agent)
			dbfx.Exec(t, "INSERT INTO agent_invocation_target(agent_id,target_type,target_id) VALUES ($1,'workspace',$2)", f.agent, testWorkspaceID)
			dbfx.Cleanup(t, "DELETE FROM agent_invocation_target WHERE agent_id=$1", f.agent)
			member, _ := createEphemeralMember(t, testWorkspaceID, "resume-peer", "member")
			agent, err := testHandler.Queries.GetAgent(t.Context(), parseUUID(f.agent))
			if err != nil || !testHandler.canInvokeAgent(t.Context(), agent, "member", member, member, testWorkspaceID) {
				t.Fatal("peer cannot request work from shared agent")
			}
			project := dbfx.Project(t, "Shared work")
			linkBoardRepository(t, project)
			const original = "Draft the release notes"
			fields := map[string]any{"title": original, "status": "todo", "project_id": project}
			if source == "assignment" {
				fields["assignee_type"] = "agent"
				fields["assignee_id"] = f.agent
			}
			issue := createIssueForTest(t, fields)
			dbfx.Cleanup(t, "DELETE FROM comment WHERE issue_id=$1", issue.ID)
			dbfx.Cleanup(t, "DELETE FROM agent_task_queue WHERE issue_id=$1", issue.ID)
			dbfx.Cleanup(t, "DELETE FROM task_token WHERE workspace_id=$1 AND agent_id=$2", testWorkspaceID, f.agent)
			path := "/api/issues/" + issue.ID + "/comments"
			post := func(author, body string) CommentResponse {
				t.Helper()
				req := newRequestAs(author, http.MethodPost, path, map[string]string{"content": body})
				var c CommentResponse
				testutil.Call(t, testHandler.CreateComment, withURLParam(req, "id", issue.ID)).Want(http.StatusCreated).JSON(&c)
				return c
			}
			const extra = "Include the rollback instructions"
			var root CommentResponse
			if source != "assignment" {
				root = post(testUserID, agentMention("Agent", f.agent)+" "+original)
			}
			first := claimProjectWork(t, f.primary.RuntimeID, true)
			if first == nil || !first.ProjectHandoff.Valid() || (source != "assignment" && (first.TriggerCommentID == nil || *first.TriggerCommentID != root.ID)) {
				t.Fatal("missing project grant or original mention")
			}
			report := startTraeDisconnect(t, *first, testUserID)
			h := first.ProjectHandoff
			h.Files = []protocol.ProjectEdit{{Path: "draft.md", Created: true, Content: []byte("Draft")}}
			report.ExecutionRelease.ProjectHandoff = h
			report.ExecutionRelease.ProjectEditDigest = h.Digest()
			fail := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+first.ID+"/fail", report)
			testutil.Call(t, testHandler.FailTask, withURLParam(fail, "taskId", first.ID)).Want(http.StatusOK)
			var child string
			dbfx.QueryRow(t, "SELECT id FROM agent_task_queue WHERE retry_of_task_id=$1 AND status='deferred'", first.ID).Scan(&child)
			if state, replyDuringRetry := strings.CutSuffix(source, " reply"); replyDuringRetry {
				if state == "queued" {
					dbfx.Exec(t, "UPDATE agent_task_queue SET fire_at=now()-interval '1 second' WHERE id=$1", child)
					if err := testHandler.TaskService.PromoteDueDeferredTasksForRuntime(t.Context(), parseUUID(first.RuntimeID)); err != nil {
						t.Fatal(err)
					}
				} else {
					dbfx.Exec(t, "UPDATE agent_task_queue SET fire_at=now()+interval '1 minute' WHERE id=$1", child)
				}
				before := taskStatus(t, child)
				if before != state {
					t.Fatalf("unexpected retry state: %s", before)
				}
				if state == "deferred" {
					t.Run("disabled ignores backoff", func(t *testing.T) {
						withFeatureFlag(t, testHandler, featureflags.TeamFallback, false)
						pending, err := testHandler.hasPendingTaskForIssueAndAgent(t.Context(), parseUUID(issue.ID), agent.ID, commentTriggerComputeOptions{ThreadCommentID: parseUUID(root.ID)})
						if err != nil || pending {
							t.Fatalf("native comment dispatch treated a deferred retry as queued: %v", err)
						}
					})
				}
				reply := newRequestAs(member, http.MethodPost, path, map[string]string{
					"content": agentMention("Agent", f.agent) + " " + extra, "parent_id": root.ID,
				})
				var follow CommentResponse
				testutil.Call(t, testHandler.CreateComment, withURLParam(reply, "id", issue.ID)).Want(http.StatusCreated).JSON(&follow)
				if len(follow.TriggerOutcomes) != 1 || follow.TriggerOutcomes[0].TargetID != f.agent || follow.TriggerOutcomes[0].Status != DispatchCoalesced {
					t.Errorf("expected a coalesced receipt, got %+v", follow.TriggerOutcomes)
				}
				if n := taskCountFor(t, issue.ID, f.agent); n != 2 || taskStatus(t, child) != before {
					t.Errorf("reply left %d tasks and retry status %s, want just the original and %s retry", n, taskStatus(t, child), before)
				}
				if dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE id=$1 AND originator_user_id=$2 AND accountable_user_id=$2 AND trigger_comment_id=$3 AND $4=ANY(coalesced_comment_ids)", child, member, follow.ID, root.ID) != 1 {
					t.Error("reply did not update the pending run and retain the original instructions")
				}
				if before == "deferred" {
					if next := claimProjectWork(t, first.RuntimeID, true); next != nil {
						t.Fatal("reply bypassed retry delay")
					}
					dbfx.Exec(t, "UPDATE agent_task_queue SET fire_at=now()-interval '1 second' WHERE id=$1", child)
				}
				next := claimProjectWork(t, first.RuntimeID, true)
				if next == nil || next.ID != child || next.ProjectHandoffDigest != h.Digest() || !slices.Contains(next.DeliveredCommentIDs, follow.ID) || !slices.Contains(next.DeliveredCommentIDs, root.ID) {
					t.Fatal("retry lost project edits or a comment")
				}
				start := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+child+"/start", map[string]any{"runtime_id": next.RuntimeID, "dispatched_at": *next.DispatchedAt, "capabilities": []string{protocol.DaemonCapabilityProjectHandoffV2}})
				var ack AgentTaskResponse
				testutil.Call(t, testHandler.StartTask, withURLParam(start, "taskId", child)).Want(http.StatusOK).JSON(&ack)
				if ack.ProjectHandoff == nil || ack.ProjectHandoff.Digest() != h.Digest() {
					t.Fatal("reply lost draft")
				}
				return
			}
			if source == "assignment" {
				t.Run("disabled retains native preview", func(t *testing.T) {
					withFeatureFlag(t, testHandler, featureflags.TeamFallback, false)
					native := previewCommentTriggersForTest(t, issue.ID, map[string]any{"content": extra})
					if len(native.Agents) != 1 || native.Agents[0].ID != f.agent {
						t.Fatal("disabled feature changed the native assignee trigger")
					}
				})
				plain := previewCommentTriggersForTest(t, issue.ID, map[string]any{"content": extra})
				named := previewCommentTriggersForTest(t, issue.ID, map[string]any{"content": agentMention("Agent", f.agent) + " " + extra})
				skill := previewCommentTriggersForTest(t, issue.ID, map[string]any{"content": "[Review](slash://skill/" + project + ")"})
				if len(plain.Agents) != 0 || len(skill.Agents) != 1 || len(named.Agents) != 1 || named.Agents[0].ID != f.agent {
					t.Fatal("preview must distinguish project discussion from an explicit request")
				}
			}
			note := post(member, extra)
			if n := taskCountFor(t, issue.ID, f.agent); n != 2 {
				t.Fatalf("plain comment left %d tasks, want only original and retry; rows triggered by peer with peer authority: %d", n, dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND trigger_comment_id=$2 AND originator_user_id=$3", issue.ID, note.ID, member))
			}
			if note.AuthorID != member || note.AuthorType != "member" || len(note.Supplements) != 0 {
				t.Fatal("plain comment changed attribution or triggered additional work")
			}
			dbfx.Exec(t, "UPDATE agent_task_queue SET fire_at=now()-interval '1 second' WHERE id=$1", child)
			runtime, provider := f.primary.RuntimeID, "traecli"
			capabilities := []string{protocol.DaemonCapabilityProjectHandoffV2}
			if source == "assignment" {
				// The backup supports live steering. The primary cannot
				// negotiate it, even if the client offers the capability.
				dbfx.Exec(t, "UPDATE agent_runtime SET status='offline',last_seen_at=now()-interval '1 hour' WHERE id=$1", f.primary.RuntimeID)
				runtime, provider = f.backup.RuntimeID, "claude"
				capabilities = append(capabilities, protocol.DaemonCapabilityTaskSupplementV1)
			}
			next := claimProjectWork(t, runtime, true)
			if next == nil || next.ID != child || next.ProjectHandoffDigest != h.Digest() || next.PriorSessionID != "" || (source == "mention" && (next.TriggerCommentID == nil || *next.TriggerCommentID != root.ID || !slices.Contains(next.DeliveredCommentIDs, root.ID))) || (source == "assignment" && next.TriggerCommentID != nil) || slices.Contains(next.DeliveredCommentIDs, note.ID) {
				t.Fatal("retry lost original work or misreported delivery")
			}
			if dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE id=$1 AND originator_user_id=$2 AND accountable_user_id=$2", child, testUserID) != 1 {
				t.Fatal("retry changed original authority")
			}
			raw, err := json.Marshal(next)
			if err != nil {
				t.Fatal(err)
			}
			var task daemon.Task
			if err := json.Unmarshal(raw, &task); err != nil {
				t.Fatal(err)
			}
			prompt := daemon.BuildPrompt(task, provider)
			if (source == "mention" && !strings.Contains(prompt, original)) || !strings.Contains(prompt, "--roots-only --summary") {
				t.Fatal("missing trigger or discussion scan")
			}
			if strings.Contains(prompt, extra) {
				t.Fatal("plain comment replaced the assigned instructions")
			}
			start := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+child+"/start", map[string]any{"runtime_id": next.RuntimeID, "dispatched_at": *next.DispatchedAt, "capabilities": capabilities})
			var ack AgentTaskResponse
			testutil.Call(t, testHandler.StartTask, withURLParam(start, "taskId", child)).Want(http.StatusOK).JSON(&ack)
			if ack.ProjectHandoff == nil || ack.ProjectHandoff.Digest() != h.Digest() {
				t.Fatal("retry lost draft")
			}
			req := newRequest(http.MethodGet, path+"?roots_only=true&summary=true", nil)
			req.Header.Del("X-User-ID")
			req.Header.Set("Authorization", "Bearer "+next.AuthToken)
			read := middleware.Auth(testHandler.Queries, nil, nil)(middleware.RequireWorkspaceMember(testHandler.Queries)(http.HandlerFunc(testHandler.ListComments)))
			var comments []CommentResponse
			testutil.Call(t, read.ServeHTTP, withURLParam(req, "id", issue.ID)).Want(http.StatusOK).JSON(&comments)
			if !slices.ContainsFunc(comments, func(c CommentResponse) bool { return c.ID == note.ID && c.AuthorID == member && c.Content == extra }) || taskCountFor(t, issue.ID, f.agent) != 2 {
				t.Fatal("retry could not read teammate's requirement or additional work was scheduled")
			}
			if source == "assignment" {
				if ack.SupplementCapability != protocol.DaemonCapabilityTaskSupplementV1 {
					t.Fatal("backup did not negotiate live steering")
				}
				dbfx.Cleanup(t, "DELETE FROM task_supplement_capability WHERE task_id=$1", child)
				dbfx.Cleanup(t, "DELETE FROM task_supplement WHERE task_id=$1", child)
				steer := newRequestAs(member, http.MethodPost, path, map[string]any{
					"content": "Add a summary now", "steer_task_ids": []string{child},
				})
				var follow CommentResponse
				testutil.Call(t, testHandler.CreateComment, withURLParam(steer, "id", issue.ID)).Want(http.StatusCreated).JSON(&follow)
				if len(follow.Supplements) != 1 || follow.Supplements[0].TaskID != child || taskCountFor(t, issue.ID, f.agent) != 2 {
					t.Fatal("explicit steering did not reach the running retry")
				}
			}
		})
	}
}
