package handler

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/multica-ai/multica/server/internal/teamquota"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func loginCollector(t *testing.T, f nativeFallbackFixture) func(string, int64, string, time.Time, int) {
	t.Helper()
	const token = "synthetic-login-monitor-only-00001"
	row := map[string]any{"workspace_id": testWorkspaceID, "runtime_id": f.primary.RuntimeID, "alias": f.primary.RuntimeID, "provider": "codex", "worker": "primary", "generation": 3, "since": time.Now().Add(-time.Hour), "share_summary": true, "login_owner_id": testUserID}
	raw, _ := json.Marshal([]any{map[string]any{"token_sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(token))), "bindings": []any{row}}})
	reg, err := teamquota.NewRegistry(raw)
	if err != nil {
		t.Fatal(err)
	}
	old, prev := testHandler.TeamQuota, testHandler.TaskService.TeamQuota
	t.Cleanup(func() { testHandler.TeamQuota = old; testHandler.TaskService.TeamQuota = prev })
	testHandler.TeamQuota = reg
	testHandler.TaskService.TeamQuota = reg
	dbfx.Cleanup(t, "DELETE FROM inbox_item WHERE workspace_id=$1 AND title='A team subscription needs sign-in' AND body=$2", testWorkspaceID, f.primary.RuntimeID)
	dbfx.Cleanup(t, "DELETE FROM team_quota_probe WHERE runtime_id=$1", f.primary.RuntimeID)
	dbfx.Cleanup(t, "DELETE FROM team_runtime_login WHERE runtime_id=$1", f.primary.RuntimeID)
	return func(worker string, generation int64, status string, at time.Time, want int) {
		t.Helper()
		r := newRequest(http.MethodPut, "/internal/team/v1/login", map[string]any{"worker": worker, "generation": generation, "status": status, "observed_at": at})
		r.Header.Set("Authorization", "Bearer "+token)
		testutil.Call(t, testHandler.ReportTeamLogin, r).Want(want)
	}
}

func TestTeamLoginTransitions(t *testing.T) {
	f := newNativeFallback(t, true)
	f.recoverPrimary(t)
	report := loginCollector(t, f)
	admin, _ := createEphemeralMember(t, testWorkspaceID, "login-admin", "admin")
	member, _ := createEphemeralMember(t, testWorkspaceID, "login-member", "member")

	now := time.Now().UTC().Add(-time.Minute)
	report("primary", 3, "provider_auth_or_access", now, 400)
	report("primary", 2, "expired", now, 400)
	report("other", 3, "expired", now, 400)
	report("primary", 3, "expired", now.Add(time.Hour), 400)
	before := f.assign(t, f.primary)
	report("primary", 3, "expired", now, 204)
	report("primary", 3, "expired", now, 204)
	report("primary", 3, "expired", now.Add(time.Second), 204)
	report("primary", 3, "active", now, 204)
	check := func(id string, want int) {
		t.Helper()
		if n := dbfx.Count(t, "SELECT count(*) FROM inbox_item WHERE workspace_id=$1 AND recipient_id=$2 AND title='A team subscription needs sign-in' AND body=$3", testWorkspaceID, id, f.primary.RuntimeID); n != want {
			t.Fatalf("login notifications = %d, want %d", n, want)
		}
	}
	check(admin, 1)
	check(member, 0)
	after := f.assign(t, f.backup)
	report("primary", 3, "active", now.Add(2*time.Second), 204)
	f.assign(t, f.primary)
	for _, task := range []nativeFallbackTask{before, after} {
		if dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE id=$1 AND runtime_id=$2", task.id, f.backup.RuntimeID) != 1 {
			t.Fatal("failed to retain backup selection")
		}
	}
	report("primary", 3, "expired", now.Add(3*time.Second), 204)
	check(admin, 2)
	check(member, 0)
}

func TestTeamLoginPrelaunch(t *testing.T) {
	f := newNativeFallback(t, true)
	f.recoverPrimary(t)
	report := loginCollector(t, f)
	task := f.assign(t, f.primary)
	f.deliver(t, task, f.primary, false)
	release := nativeRelease(t, task)
	report("primary", 3, "expired", time.Now().UTC().Add(-time.Second), 204)
	for range 2 {
		req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+task.id+"/start", map[string]string{"runtime_id": release.RuntimeID, "dispatched_at": release.DispatchedAt})
		testutil.Call(t, testHandler.StartTask, withURLParam(req, "taskId", task.id)).Want(http.StatusConflict)
	}
	if taskCountFor(t, task.issue, f.agent) != 2 || dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE retry_of_task_id=$1 AND runtime_id=$2 AND status='queued'", task.id, f.backup.RuntimeID) != 1 {
		t.Fatal("missing unique successor after login expired")
	}
}

func TestTeamLoginStartFence(t *testing.T) {
	f := newNativeFallback(t, true)
	f.recoverPrimary(t)
	report := loginCollector(t, f)
	task := f.assign(t, f.primary)
	f.deliver(t, task, f.primary, false)
	current, err := testHandler.Queries.GetAgentTask(t.Context(), parseUUID(task.id))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(-time.Minute)
	report("primary", 3, "expired", now, 204)
	svc := testHandler.TaskService
	claim := db.LockAgentTaskStartClaimParams{ID: current.ID, RuntimeID: current.RuntimeID, DispatchedAt: current.DispatchedAt}
	if _, err := svc.StartTaskForClaim(t.Context(), claim); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("expired subscription started through service: %v", err)
	}
	if _, err := svc.StartTask(t.Context(), current.ID); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("expired subscription started through legacy service: %v", err)
	}
	report("primary", 3, "active", now.Add(time.Second), 204)
	if _, err := svc.StartTaskForClaim(t.Context(), claim); err != nil {
		t.Fatal(err)
	}
	report("primary", 3, "expired", now.Add(2*time.Second), 204)
	if _, err := svc.StartTaskForClaim(t.Context(), claim); err != nil {
		t.Fatal("replay of a running claim must remain valid", err)
	}
	if taskCountFor(t, task.issue, f.agent) != 1 {
		t.Fatal("expiry replayed a running task")
	}
}
