package handler

import (
	"net/http"
	"slices"
	"testing"

	"github.com/multica-ai/multica/server/internal/teamfallback"
)

func TestTeamFallbackRoundTrip(t *testing.T) {
	for _, scenario := range []string{"offline primary", "reorder while queued"} {
		t.Run(scenario, func(t *testing.T) {
			id, rows := fallbackAPIFixture(t)
			f := nativeFallbackFixture{agent: id, primary: rows[0], backup: rows[1]}
			dbfx.Cleanup(t, "DELETE FROM team_task_fallback WHERE workspace_id=$1 AND agent_id=$2", testWorkspaceID, id)

			check := func(got fallbackConfig, version int64, want []teamfallback.Row) {
				t.Helper()
				if got.Version != version || !slices.Equal(got.Rows, want) {
					t.Fatalf("got %+v, want v%d %+v", got, version, want)
				}
			}
			initial := callFallbackAPI(t, id, http.MethodGet, nil, http.StatusOK)
			check(initial, 0, rows[:1])
			saved := callFallbackAPI(t, id, http.MethodPut, fallbackConfig{Version: initial.Version, Rows: rows}, http.StatusOK)
			check(saved, 1, rows)

			if scenario == "offline primary" {
				dbfx.Exec(t, `UPDATE agent_runtime SET status='offline', last_seen_at=now()-interval '1 hour'
                    WHERE workspace_id=$1 AND id=$2`, testWorkspaceID, f.primary.RuntimeID)
				task := f.assign(t, f.backup)
				f.deliver(t, task, f.backup, false)
			} else {
				old := f.assign(t, f.primary)
				reversed := []teamfallback.Row{f.backup, f.primary}
				saved = callFallbackAPI(t, id, http.MethodPut, fallbackConfig{Version: saved.Version, Rows: reversed}, http.StatusOK)
				check(saved, 2, reversed)
				fresh := f.assign(t, f.backup)
				snapshot := func(task nativeFallbackTask) fallbackConfig {
					t.Helper()
					var got fallbackConfig
					dbfx.QueryRow(t, `SELECT version,candidates FROM team_task_fallback
                        WHERE workspace_id=$1 AND agent_id=$2 AND task_id=$3`, testWorkspaceID, id, task.id).Scan(&got.Version, &got.Rows)
					return got
				}
				check(snapshot(old), 1, rows)
				check(snapshot(fresh), 2, reversed)
				f.deliver(t, old, f.primary, true)
			}

			check(callFallbackAPI(t, id, http.MethodGet, nil, http.StatusOK), saved.Version, saved.Rows)
			var first teamfallback.Row
			dbfx.QueryRow(t, `SELECT runtime_id,model,thinking_level FROM agent WHERE workspace_id=$1 AND id=$2`,
				testWorkspaceID, id).Scan(&first.RuntimeID, &first.Model, &first.ThinkingLevel)
			if first != saved.Rows[0] {
				t.Fatalf("native agent after delivery = %+v, want %+v", first, saved.Rows[0])
			}
		})
	}
}
