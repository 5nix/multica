package handler

import (
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestTeamProjectFreshRerun(t *testing.T) {
	for _, tc := range []struct {
		name                                                           string
		fresh, issueRoute, scratch, legacy, outsider, noHistory, grant bool
	}{
		{name: "fresh project", fresh: true, grant: true},
		{name: "reuse project"},
		{name: "reuse issue", issueRoute: true},
		{name: "no resumable history", noHistory: true},
		{name: "fresh scratch", fresh: true, scratch: true},
		{name: "legacy worker", fresh: true, legacy: true},
		{name: "private project outsider", fresh: true, outsider: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var f nativeFallbackFixture
			var project, base, issue, source string
			if tc.scratch {
				f = newNativeFallback(t, true)
				f.useTrae(t, &f.primary)
				f.recoverPrimary(t)
				task := f.assign(t, f.primary)
				issue, source = task.issue, task.id
			} else {
				f, project, base, issue, _ = newProjectWork(t)
				dbfx.QueryRow(t, `SELECT id FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2 AND status='queued'`, issue, f.agent).Scan(&source)
			}
			if tc.scratch {
				dbfx.Exec(t, `UPDATE agent_task_queue SET status='completed',attempt=3,completed_at=now(),session_id='old-session',work_dir='/tmp/old-work' WHERE id=$1`, source)
			} else {
				// Capture the real checkout and dispatch generation of the selected run.
				got := claimProjectWork(t, f.primary.RuntimeID, true)
				if got == nil || got.ID != source || got.DispatchedAt == nil {
					t.Fatal("missing source claim")
				}
				startGenerationTask(t, nativeFallbackTask{id: source, issue: issue}, got.RuntimeID, *got.DispatchedAt)
				session, dir := "old-session", "/tmp/old-work"
				if tc.noHistory {
					session, dir = "", ""
				}
				if _, err := testHandler.TaskService.CompleteTask(t.Context(), parseUUID(source), completeResult(t, "First turn"), session, dir, "", false, "", ""); err != nil {
					t.Fatal(err)
				}
				dbfx.Exec(t, "UPDATE agent_task_queue SET attempt=3 WHERE id=$1", source)
			}
			req := withURLParam(newRequest(http.MethodPost, "/api/tasks/"+source+"/rerun", map[string]bool{"fresh": tc.fresh}), "taskId", source)
			handler := testHandler.RerunTaskByUser
			if tc.outsider {
				dbfx.Exec(t, `UPDATE project SET visibility='private' WHERE id=$1`, project)
				outsider := createPlainMember(t, source+"@multica.test")
				member, err := testHandler.Queries.GetMemberByUserAndWorkspace(t.Context(), db.GetMemberByUserAndWorkspaceParams{
					UserID: parseUUID(outsider), WorkspaceID: parseUUID(testWorkspaceID),
				})
				if err != nil {
					t.Fatal(err)
				}
				req = req.WithContext(middleware.SetMemberContext(req.Context(), testWorkspaceID, member))
				testutil.Call(t, handler, asUser(req, outsider)).Want(http.StatusNotFound)
				if taskCountFor(t, issue, f.agent) != 1 {
					t.Fatal("denied rerun created a task")
				}
				return
			}
			if tc.issueRoute {
				handler = testHandler.RerunIssue
				req = withURLParam(newRequest(http.MethodPost, "/api/issues/"+issue+"/rerun", map[string]string{"task_id": source}), "id", issue)
			}
			var result AgentTaskResponse
			testutil.Call(t, handler, withChatTestWorkspaceCtx(t, req)).Want(http.StatusAccepted).JSON(&result)
			got := claimProjectWork(t, f.primary.RuntimeID, !tc.legacy)
			if got == nil || got.ID != result.ID || got.ID == source || got.IssueID != issue || got.ProjectID != project || got.DispatchedAt == nil {
				t.Fatal("missing independent primary claim")
			}
			if dbfx.Count(t, `SELECT count(*) FROM agent_task_queue q JOIN team_task_fallback f ON f.task_id=q.id
 WHERE q.id=$1 AND q.rerun_of_task_id=$2 AND q.retry_of_task_id IS NULL AND q.attempt=1
 AND f.root_task_id=q.id AND f.row_index=0 AND f.retries=0 AND f.project_handoff IS NULL`, got.ID, source) != 1 {
				t.Fatal("rerun lost lineage or inherited a previous attempt")
			}
			session, dir := "", ""
			if !tc.fresh && !tc.noHistory {
				session, dir = "old-session", "/tmp/old-work"
			}
			if got.PriorSessionID != session || got.PriorWorkDir != dir || got.ProjectHandoffDigest != "" {
				t.Fatal("unexpected session, directory or previous edits")
			}
			if got.ExecutionReleaseSupported != tc.grant {
				t.Fatalf("release support = %v, want %v", got.ExecutionReleaseSupported, tc.grant)
			}
			if !tc.grant {
				if got.ProjectHandoff != nil || dbfx.Count(t, `SELECT count(*) FROM team_task_fallback WHERE task_id=$1 AND release_runtime_id IS NULL AND release_dispatched_at IS NULL AND release_project IS NULL`, got.ID) != 1 {
					t.Fatal("unexpected release grant")
				}
				return
			}
			if !got.ProjectHandoff.Valid() || len(got.ProjectHandoff.Files) != 0 || got.ProjectHandoff.Checkout.ProjectID != project || got.ProjectHandoff.Checkout.Ref != base ||
				dbfx.Count(t, `SELECT count(*) FROM team_task_fallback WHERE task_id=$1 AND release_runtime_id=$2 AND release_dispatched_at=$3::text::timestamptz AND release_project=$4::jsonb`, got.ID, f.primary.RuntimeID, *got.DispatchedAt, got.ProjectHandoff.Checkout) != 1 {
				t.Fatal("missing clean project grant for this dispatch")
			}
		})
	}
}
