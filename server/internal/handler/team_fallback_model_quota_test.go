package handler

import (
	"net/http"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/teamfallback"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func TestTeamFallbackModelQuota(t *testing.T) {
	for _, tc := range []struct {
		name, alternate string
		limits          []string
		wantIndex       int
		early, wait     bool
	}{
		{name: "before dispatch", alternate: "sonnet", limits: []string{"weekly_opus"}, wantIndex: 2, early: true},
		{name: "before start", alternate: "sonnet", limits: []string{"weekly_opus"}, wantIndex: 2},
		{name: "same family", alternate: "opus", limits: []string{"weekly_opus"}, wantIndex: 3},
		{name: "subscription", alternate: "sonnet", limits: []string{"weekly"}, wantIndex: 3},
		{name: "both limits", alternate: "sonnet", limits: []string{"weekly_opus", "weekly"}, wantIndex: 3},
		{name: "wait for alternate", alternate: "sonnet", limits: []string{"weekly_opus", "weekly_sonnet"}, wantIndex: 2, wait: true},
		{name: "wait for subscription", alternate: "sonnet", limits: []string{"weekly_opus", "weekly"}, wantIndex: 2, wait: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNativeFallback(t, true)
			first := f.backup
			first.Model = "claude-opus-4-6"
			next := teamfallback.Row{RuntimeID: first.RuntimeID, Model: tc.alternate, ThinkingLevel: "medium"}
			rows := []teamfallback.Row{f.primary, first, next}
			if !tc.wait {
				rows = append(rows, teamfallback.Row{RuntimeID: dbfx.Runtime(t, "Last", testutil.Cols{"provider": "codex"}), Model: "gpt-test", ThinkingLevel: "low"})
			}
			dbfx.Exec(t, "UPDATE team_agent_fallback SET rows=$3 WHERE workspace_id=$1 AND agent_id=$2", testWorkspaceID, f.agent, rows)
			dbfx.Cleanup(t, "DELETE FROM runtime_rate_limit WHERE runtime_id=$1", first.RuntimeID)
			stamp := time.Now().UTC().Add(-time.Minute)
			observe := func(status string, kinds ...string) {
				t.Helper()
				stamp = stamp.Add(time.Second)
				var windows []map[string]any
				for _, kind := range kinds {
					windows = append(windows, map[string]any{"kind": kind, "status": status, "used_percent": 15})
				}
				snapshot := map[string]any{"source": "native", "observed_at": stamp, "windows": windows}
				dbfx.Exec(t, `INSERT INTO runtime_rate_limit(runtime_id,workspace_id,snapshot,observed_at) VALUES($1,$2,$3,$4)
				ON CONFLICT(runtime_id) DO UPDATE SET snapshot=EXCLUDED.snapshot, observed_at=EXCLUDED.observed_at, updated_at=now()`, first.RuntimeID, testWorkspaceID, snapshot, stamp)
			}
			if tc.early {
				observe("rejected", tc.limits...)
			}
			task := f.assign(t, first)
			if !tc.early {
				claim := f.deliver(t, task, first, false)
				observe("rejected", tc.limits...)
				for range 2 {
					req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+task.id+"/start", map[string]string{"runtime_id": first.RuntimeID, "dispatched_at": *claim.DispatchedAt})
					testutil.Call(t, testHandler.StartTask, withURLParam(req, "taskId", task.id)).Want(http.StatusConflict)
				}
				if taskCountFor(t, task.issue, f.agent) != 2 {
					t.Fatal("expected one successor")
				}
				parent := task.id
				dbfx.QueryRow(t, "SELECT id FROM agent_task_queue WHERE retry_of_task_id=$1 AND status='queued'", parent).Scan(&task.id)
			}
			want := rows[tc.wantIndex]
			var index int
			var waiting bool
			dbfx.QueryRow(t, "SELECT row_index, waiting FROM team_task_fallback WHERE task_id=$1", task.id).Scan(&index, &waiting)
			if index != tc.wantIndex || waiting != tc.wait {
				t.Fatalf("row=%d waiting=%v, want row=%d (%s) waiting=%v", index, waiting, tc.wantIndex, want.Model, tc.wait)
			}
			if tc.wait {
				dbfx.Exec(t, "DELETE FROM runtime_rate_limit WHERE runtime_id=$1", first.RuntimeID)
				for _, kind := range []string{"", "weekly_opus"} {
					if kind != "" {
						observe("allowed", kind)
					}
					if got, err := testHandler.TaskService.ClaimTaskForRuntime(t.Context(), parseUUID(first.RuntimeID)); err != nil || got != nil {
						t.Fatalf("unexpected recovery for %q: claimed=%v error=%v", kind, got != nil, err)
					}
				}
				assertWaitNotices(t, task.id, testUserID, 1)
				observe("allowed", tc.limits[1])
			}
			got := f.deliver(t, task, want, true)
			startGenerationTask(t, task, got.RuntimeID, *got.DispatchedAt)
		})
	}
}
