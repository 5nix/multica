package handler

import (
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

func TestTeamFallbackLivenessWithoutClaimPoll(t *testing.T) {
	f := newNativeFallback(t, true)
	f.recoverPrimary(t)
	task := f.assign(t, f.primary)
	check := func(runtime string, waiting bool) {
		t.Helper()
		var selected string
		var paused bool
		dbfx.QueryRow(t, `SELECT q.runtime_id,f.waiting FROM agent_task_queue q JOIN team_task_fallback f ON f.task_id=q.id WHERE q.id=$1 AND q.status='queued'`, task.id).Scan(&selected, &paused)
		if selected != runtime || paused != waiting {
			t.Fatalf("wrong queued selection: waiting=%v, expected waiting=%v, runtime matched=%v", paused, waiting, selected == runtime)
		}
	}
	deregister := func(id string) {
		t.Helper()
		req := newRequest(http.MethodPost, "/api/daemon/deregister", map[string]any{"runtime_ids": []string{id}})
		testutil.Call(t, testHandler.DaemonDeregister, req).Want(http.StatusOK)
	}
	recoverRuntime := func(id string) {
		t.Helper()
		rt, err := testHandler.Queries.GetAgentRuntime(t.Context(), parseUUID(id))
		if err != nil {
			t.Fatal(err)
		}
		if err := testHandler.recordHeartbeat(t.Context(), rt, nil); err != nil {
			t.Fatal(err)
		}
	}
	deregister(f.primary.RuntimeID)
	check(f.backup.RuntimeID, false)
	deregister(f.backup.RuntimeID)
	check(f.backup.RuntimeID, true)
	recoverRuntime(f.primary.RuntimeID)
	check(f.backup.RuntimeID, true)
	recoverRuntime(f.backup.RuntimeID)
	check(f.backup.RuntimeID, false)
	f.deliver(t, task, f.backup, false)
}
