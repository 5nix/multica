package handler

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/teamfallback"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func TestTeamAGYModelSwitch(t *testing.T) {
	for _, tc := range []struct {
		name, secondModel     string
		exhaustedAtAssignment bool
		wantIndex             int
	}{
		{"switch groups before start", "Flash", false, 1},
		{"skip exhausted group at assignment", "Flash", true, 1},
		{"skip case alias of exhausted group before start", "pro", false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSharedQuota(t)
			runtime := f.primary.RuntimeID
			dbfx.Exec(t, "UPDATE agent_runtime SET provider='agy' WHERE workspace_id=$1 AND id=$2", testWorkspaceID, runtime)
			f.binding.Provider = "agy"
			f.binding.Groups = []string{"Pro", "Flash"}
			useSharedQuota(f.registry(t))

			rows := []teamfallback.Row{
				{RuntimeID: runtime, Model: "Pro"},
				{RuntimeID: runtime, Model: tc.secondModel},
				{RuntimeID: f.backup.RuntimeID, Model: f.backup.Model},
			}
			cache := withModelListStores(t)
			if err := cache.Put(t.Context(), runtime, []ModelEntry{{ID: "Pro"}, {ID: tc.secondModel}}, nil, true); err != nil {
				t.Fatal(err)
			}
			if err := cache.Put(t.Context(), f.backup.RuntimeID, []ModelEntry{{ID: f.backup.Model}}, nil, true); err != nil {
				t.Fatal(err)
			}
			saved := callFallbackAPI(t, f.agent, http.MethodPut, fallbackConfig{Version: 1, Rows: rows}, http.StatusOK)
			if !slices.Equal(saved.Rows, rows) {
				t.Fatalf("saved rows %+v, want %+v", saved.Rows, rows)
			}

			pro, flash := f.report(time.Minute, 20), f.report(time.Minute, 30)
			pro.Group, flash.Group = "Pro", "Flash"
			f.put(t, http.StatusNoContent, pro, flash)
			exhaustPro := func() {
				t.Helper()
				full := f.report(time.Second, 100)
				full.Group = "Pro"
				f.put(t, http.StatusNoContent, full)
				useSharedQuota(f.registry(t))
			}
			if tc.exhaustedAtAssignment {
				exhaustPro()
			}
			project := dbfx.Project(t, "Model selection")
			issue := createIssueForTest(t, map[string]any{
				"title": "Choose a model", "allow_duplicate": true, "status": "todo",
				"project_id": project, "assignee_type": "agent", "assignee_id": f.agent,
			})
			dbfx.Cleanup(t, "DELETE FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2", issue.ID, f.agent)
			dbfx.Cleanup(t, "DELETE FROM task_token WHERE workspace_id=$1 AND agent_id=$2", testWorkspaceID, f.agent)
			task := nativeFallbackTask{issue: issue.ID}
			dbfx.QueryRow(t, "SELECT id FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2 AND status='queued'", issue.ID, f.agent).Scan(&task.id)
			start := func(claim AgentTaskResponse, status int) {
				t.Helper()
				if claim.ProjectID != project || claim.DispatchedAt == nil {
					t.Fatalf("task %s missing project or dispatch timestamp", claim.ID)
				}
				req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+claim.ID+"/start", map[string]string{
					"runtime_id": claim.RuntimeID, "dispatched_at": *claim.DispatchedAt,
				})
				testutil.Call(t, testHandler.StartTask, withURLParam(req, "taskId", claim.ID)).Want(status)
			}
			wantTasks := 1
			if !tc.exhaustedAtAssignment {
				first := f.deliver(t, task, rows[0], false)
				exhaustPro()
				start(first, http.StatusConflict)
				child := nativeFallbackTask{issue: issue.ID}
				var queuedRuntime string
				dbfx.QueryRow(t, "SELECT id, runtime_id FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2 AND retry_of_task_id=$3 AND status='queued'", issue.ID, f.agent, first.ID).Scan(&child.id, &queuedRuntime)
				start(first, http.StatusConflict)
				if queuedRuntime != rows[tc.wantIndex].RuntimeID {
					t.Fatalf("retry queued on %s, want row %+v", queuedRuntime, rows[tc.wantIndex])
				}
				task = child
				wantTasks = 2
			}
			selected := f.deliver(t, task, rows[tc.wantIndex], true)
			start(selected, http.StatusOK)
			if n := taskCountFor(t, issue.ID, f.agent); n != wantTasks {
				t.Fatalf("got %d tasks, want %d", n, wantTasks)
			}
		})
	}
}
