package handler

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/service"
)

// Once a configuration becomes single-row again the new task has no route
// marker. The previous task's marker still limits reuse of its local files.
func TestTeamFallbackIssueExitNativeClaim(t *testing.T) {
	for _, mode := range []string{"rerun", "followup", "same runtime", "bridge-rerun", "bridge-followup"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			f := newNativeFallback(t, true)
			previous := f.backup
			if mode == "same runtime" {
				f.recoverPrimary(t)
				previous = f.primary
			}
			first := f.assign(t, previous)
			f.deliver(t, first, previous, false)
			id := parseUUID(first.id)
			if _, err := testHandler.TaskService.StartTask(ctx, id); err != nil {
				t.Fatal(err)
			}
			const dir = "/tmp/prior-issue-dir"
			const session = "prior-issue-session"
			if _, err := testHandler.TaskService.CompleteTask(ctx, id, completeResult(t, "previous answer"), session, dir, "", false, "", ""); err != nil {
				t.Fatal(err)
			}
			dbfx.Exec(t, "UPDATE team_agent_fallback SET rows=rows-1, version=version+1 WHERE agent_id=$1", f.agent)
			f.recoverPrimary(t)
			issue, err := testHandler.Queries.GetIssue(ctx, parseUUID(first.issue))
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(mode, "bridge-") {
				// A native turn on the same runtime legitimately inherits the
				// directory. It must not turn it into a portable checkout.
				bind := func(runtime, model, thinking string) {
					dbfx.Exec(t, "UPDATE agent SET runtime_id=$2,model=$3,thinking_level=$4 WHERE id=$1", f.agent, runtime, model, thinking)
				}
				bind(f.backup.RuntimeID, f.backup.Model, f.backup.ThinkingLevel)
				middle, err := testHandler.TaskService.EnqueueTaskForIssueByActor(ctx, issue, parseUUID(testUserID))
				if err != nil || service.IsTeamFallbackTask(middle) {
					t.Fatal("expected native bridge", err)
				}
				id = middle.ID
				got := f.deliver(t, nativeFallbackTask{issue: first.issue, id: uuidToString(id)}, f.backup, false)
				if got.PriorWorkDir != dir || got.PriorSessionID != session {
					t.Fatal("bridge lost local context")
				}
				if _, err = testHandler.TaskService.StartTask(ctx, id); err != nil {
					t.Fatal(err)
				}
				if _, err = testHandler.TaskService.CompleteTask(ctx, id, completeResult(t, "native turn"), session, dir, "", false, "", ""); err != nil {
					t.Fatal(err)
				}
				bind(f.primary.RuntimeID, f.primary.Model, f.primary.ThinkingLevel)
			}
			var next nativeFallbackTask
			next.issue = first.issue
			if strings.HasSuffix(mode, "followup") {
				task, err := testHandler.TaskService.EnqueueTaskForIssueByActor(ctx, issue, parseUUID(testUserID))
				if err != nil || service.IsTeamFallbackTask(task) || task.ForceFreshSession {
					t.Fatal("expected native follow-up", err)
				}
				next.id = uuidToString(task.ID)
			} else {
				task, err := testHandler.TaskService.RerunIssue(ctx, issue.ID, id, pgtype.UUID{}, parseUUID(testUserID), false, nil)
				if err != nil || task == nil || service.IsTeamFallbackTask(*task) || task.RerunOfTaskID != id {
					t.Fatal("expected native rerun", err)
				}
				next.id = uuidToString(task.ID)
			}
			got := f.deliver(t, next, f.primary, strings.HasSuffix(mode, "followup"))
			if mode == "same runtime" {
				if got.PriorWorkDir != dir || got.PriorSessionID != session {
					t.Fatal("same-runtime continuation lost context")
				}
			} else if got.PriorWorkDir != "" || got.PriorSessionID != "" {
				t.Fatal("native claim inherited a different runtime's routed context")
			}
		})
	}
}
