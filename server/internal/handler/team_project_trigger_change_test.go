package handler

import (
	"net/http"
	"slices"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestTeamProjectTriggerChange(t *testing.T) {
	for _, change := range []string{"edit", "delete", "conflict"} {
		t.Run(change, func(t *testing.T) {
			f := newNativeFallback(t, true)
			f.useTrae(t, &f.primary)
			f.recoverPrimary(t)
			dbfx.Exec(t, "UPDATE agent SET visibility='workspace', permission_mode='public_to' WHERE id=$1", f.agent)
			dbfx.Exec(t, "INSERT INTO agent_invocation_target(agent_id,target_type,target_id) VALUES ($1,'workspace',$2)", f.agent, testWorkspaceID)
			dbfx.Cleanup(t, "DELETE FROM agent_invocation_target WHERE agent_id=$1", f.agent)
			author, _ := createEphemeralMember(t, testWorkspaceID, "trigger-author", "member")
			project := dbfx.Project(t, "Shared release")
			const base = "0123456789abcdef0123456789abcdef01234567"
			addSecondProjectRepo(t, project, boardRepoURL, base)
			dbfx.Cleanup(t, "DELETE FROM project_resource WHERE project_id=$1", project)
			issue := createIssueForTest(t, map[string]any{"title": "Release checklist", "status": "todo", "project_id": project})
			dbfx.Cleanup(t, "DELETE FROM comment WHERE issue_id=$1", issue.ID)
			dbfx.Cleanup(t, "DELETE FROM agent_task_queue WHERE issue_id=$1", issue.ID)
			dbfx.Cleanup(t, "DELETE FROM task_token WHERE workspace_id=$1 AND agent_id=$2", testWorkspaceID, f.agent)

			mention := agentMention("Agent", f.agent)
			original := mention + " Draft release notes"
			revised := mention + " Prepare a rollback plan"
			post := newRequestAs(author, http.MethodPost, "/api/issues/"+issue.ID+"/comments", map[string]string{"content": original})
			var root CommentResponse
			testutil.Call(t, testHandler.CreateComment, withURLParam(post, "id", issue.ID)).Want(http.StatusCreated).JSON(&root)
			if root.AuthorType != "member" || root.AuthorID != author || root.Revision < 1 || len(root.TriggerOutcomes) != 1 || root.TriggerOutcomes[0].TargetID != f.agent {
				t.Fatal("member mention did not target the shared agent")
			}
			first := claimProjectWork(t, f.primary.RuntimeID, true)
			if first == nil || first.DispatchedAt == nil || first.IssueID != issue.ID || first.ProjectID != project || !first.ProjectHandoff.Valid() ||
				first.TriggerCommentID == nil || *first.TriggerCommentID != root.ID || first.TriggerCommentContent != original {
				t.Fatal("primary did not receive the original project mention")
			}
			report := startTraeDisconnect(t, *first, testUserID)
			draft := first.ProjectHandoff
			draft.Files = []protocol.ProjectEdit{{Path: "draft.md", Created: true, Content: []byte("Release draft")}}
			report.ExecutionRelease.ProjectHandoff = draft
			report.ExecutionRelease.ProjectEditDigest = draft.Digest()
			fail := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+first.ID+"/fail", report)
			testutil.Call(t, testHandler.FailTask, withURLParam(fail, "taskId", first.ID)).Want(http.StatusOK)
			var retry string
			var stored protocol.ProjectHandoff
			dbfx.QueryRow(t, `SELECT q.id, f.project_handoff FROM agent_task_queue q JOIN team_task_fallback f ON f.task_id=q.id
				WHERE q.issue_id=$1 AND q.agent_id=$2 AND q.retry_of_task_id=$3 AND q.trigger_comment_id=$4
				AND q.status='deferred' AND f.root_task_id=$3 AND f.project_handoff IS NOT NULL`,
				issue.ID, f.agent, first.ID, root.ID).Scan(&retry, &stored)
			if stored.Digest() != draft.Digest() || taskCountFor(t, issue.ID, f.agent) != 2 || taskStatus(t, first.ID) != "failed" {
				t.Fatal("disconnect did not leave exactly one deferred successor")
			}

			path := "/api/comments/" + root.ID
			edit := func(revision int64, want int) CommentResponse {
				t.Helper()
				req := newRequestAs(author, http.MethodPut, path, map[string]any{"content": revised, "expected_revision": revision})
				result := testutil.Call(t, testHandler.UpdateComment, withURLParam(req, "commentId", root.ID)).Want(want)
				var updated CommentResponse
				if want == http.StatusOK {
					result.JSON(&updated)
				}
				return updated
			}
			switch change {
			case "conflict":
				edit(root.Revision+1, http.StatusConflict)
				saved, err := testHandler.Queries.GetComment(t.Context(), parseUUID(root.ID))
				if err != nil || saved.Revision != root.Revision || saved.Content != original || taskStatus(t, retry) != "deferred" || taskCountFor(t, issue.ID, f.agent) != 2 {
					t.Fatalf("conflict changed the comment or its pending retry: %v", err)
				}
				dbfx.Exec(t, "UPDATE agent_runtime SET status='offline',last_seen_at=now()-interval '1 hour' WHERE id=$1", f.primary.RuntimeID)
				dbfx.Exec(t, "UPDATE agent_task_queue SET fire_at=now()-interval '1 second' WHERE id=$1", retry)
				got := claimProjectWork(t, f.backup.RuntimeID, true)
				if got == nil || got.ID != retry || got.DispatchedAt == nil || got.RuntimeID != f.backup.RuntimeID || got.TriggerCommentID == nil || *got.TriggerCommentID != root.ID ||
					got.TriggerCommentContent != original || got.ProjectHandoffDigest != draft.Digest() {
					t.Fatal("backup lost the original mention or draft after a conflicting edit")
				}
				start := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+got.ID+"/start", map[string]any{
					"runtime_id": got.RuntimeID, "dispatched_at": *got.DispatchedAt, "capabilities": []string{protocol.DaemonCapabilityProjectHandoffV2},
				})
				var started AgentTaskResponse
				testutil.Call(t, testHandler.StartTask, withURLParam(start, "taskId", got.ID)).Want(http.StatusOK).JSON(&started)
				if !started.ProjectHandoff.Valid() || started.ProjectHandoff.Digest() != draft.Digest() || taskCountFor(t, issue.ID, f.agent) != 2 {
					t.Fatal("conflict altered the draft delivered at start or scheduled extra work")
				}
				return
			case "delete":
				remove := newRequestAs(author, http.MethodDelete, path, nil)
				testutil.Call(t, testHandler.DeleteComment, withURLParam(remove, "commentId", root.ID)).Want(http.StatusNoContent)
			case "edit":
				updated := edit(root.Revision, http.StatusOK)
				if updated.ID != root.ID || updated.AuthorID != author || updated.Content != revised || updated.Revision != root.Revision+1 {
					t.Fatal("strict edit did not replace the original mention exactly once")
				}
				edit(root.Revision, http.StatusConflict)
			}

			if taskStatus(t, first.ID) != "failed" || taskStatus(t, retry) != "cancelled" {
				t.Fatal("superseded retry was not cancelled")
			}
			if dbfx.Count(t, `SELECT count(*) FROM team_task_fallback WHERE root_task_id=$1
				AND (project_handoff IS NOT NULL OR release_project IS NOT NULL)`, first.ID) != 0 {
				t.Error("superseded chain retained project handoff data")
			}
			if change == "delete" {
				if taskCountFor(t, issue.ID, f.agent) != 2 || claimProjectWork(t, f.primary.RuntimeID, true) != nil || claimProjectWork(t, f.backup.RuntimeID, true) != nil {
					t.Fatal("deleted mention scheduled more work")
				}
				return
			}

			next := claimProjectWork(t, f.primary.RuntimeID, true)
			if next == nil {
				t.Fatal("missing revised dispatch")
			}
			if next.RuntimeID != f.primary.RuntimeID || next.DispatchedAt == nil || next.IssueID != issue.ID || next.ProjectID != project ||
				next.TriggerCommentID == nil || *next.TriggerCommentID != root.ID || next.TriggerCommentContent != revised ||
				!slices.Equal(next.DeliveredCommentIDs, []string{root.ID}) || next.ProjectHandoffDigest != "" ||
				next.PriorSessionID != "" || next.PriorWorkDir != "" ||
				!next.ProjectHandoff.Valid() || next.ProjectHandoff.Checkout.Ref != base || len(next.ProjectHandoff.Files) != 0 {
				t.Fatal("revised mention did not start on a clean checkout")
			}
			if dbfx.Count(t, `SELECT count(*) FROM agent_task_queue q JOIN team_task_fallback f ON f.task_id=q.id
				WHERE q.id=$1 AND q.originator_user_id=$2 AND q.accountable_user_id=$2 AND q.retry_of_task_id IS NULL
				AND q.attempt=1 AND f.root_task_id=q.id AND f.row_index=0 AND f.retries=0 AND f.project_handoff IS NULL`, next.ID, author) != 1 {
				t.Fatal("edit did not start an independent chain for the original author")
			}
			startGenerationTask(t, nativeFallbackTask{issue: issue.ID, id: next.ID}, next.RuntimeID, *next.DispatchedAt)
			complete := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+next.ID+"/complete", map[string]string{
				"runtime_id": next.RuntimeID, "dispatched_at": *next.DispatchedAt, "output": "Done",
			})
			testutil.Call(t, testHandler.CompleteTask, withURLParam(complete, "taskId", next.ID)).Want(http.StatusOK)
			if taskStatus(t, next.ID) != "completed" || taskCountFor(t, issue.ID, f.agent) != 3 {
				t.Fatal("revised mention did not complete exactly once")
			}
		})
	}
}
