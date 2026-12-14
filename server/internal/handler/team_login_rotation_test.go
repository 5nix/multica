package handler

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func TestTeamLoginAfterQuotaRotation(t *testing.T) {
	f := newSharedQuota(t)
	f.binding.LoginOwnerID = parseUUID(testUserID)
	f.binding.Alias = "Old " + uuid.NewString()
	next := f
	next.token = uuid.NewString()
	next.binding.Generation++
	next.binding.Alias = "New " + uuid.NewString()
	next.binding.Since = f.now.Add(-time.Minute)
	admin, _ := createEphemeralMember(t, testWorkspaceID, "rotation-admin", "admin")
	dbfx.Cleanup(t, "DELETE FROM team_runtime_login WHERE runtime_id=$1", f.primary.RuntimeID)
	dbfx.Cleanup(t, "DELETE FROM inbox_item WHERE workspace_id=$1 AND title='A team subscription needs sign-in' AND body IN ($2,$3)", testWorkspaceID, f.binding.Alias, next.binding.Alias)
	useSharedQuota(f.registry(t))
	f.put(t, 204, f.report(3*time.Minute, 20))
	useSharedQuota(next.registry(t))
	current := next.report(30*time.Second, 40)
	next.put(t, 204, current)
	next.check(t, current)
	for _, reader := range []sharedQuotaFixture{f, next} {
		useSharedQuota(reader.registry(t))
		stale := reader.binding.Generation == f.binding.Generation
		at, want := f.now.Add(-10*time.Second), 1
		if stale {
			at, want = f.now.Add(-2*time.Minute), 0
			if len(sharedQuotaSummary(t, testWorkspaceID)) != 0 {
				t.Fatal("old reader exposed the replacement subscription")
			}
		}
		r := newRequest(http.MethodPut, "/internal/team/v1/login", map[string]any{"worker": reader.binding.Worker, "generation": reader.binding.Generation, "status": "expired", "observed_at": at})
		r.Header.Set("Authorization", "Bearer "+reader.token)
		result := testutil.Call(t, testHandler.ReportTeamLogin, r)
		if stale {
			result.Want(http.StatusConflict)
		} else {
			result.Want(http.StatusNoContent)
		}
		if got := dbfx.Count(t, "SELECT count(*) FROM inbox_item WHERE workspace_id=$1 AND recipient_id=$2 AND title='A team subscription needs sign-in' AND body=$3", testWorkspaceID, admin, reader.binding.Alias); got != want {
			t.Errorf("generation %d sent %d admin notices, want %d", reader.binding.Generation, got, want)
		}
	}
	next.check(t, current)
}

func TestTeamLoginBeforeQuotaRotation(t *testing.T) {
	f := newSharedQuota(t)
	f.binding.LoginOwnerID = parseUUID(testUserID)
	next := f
	next.binding.Generation++
	next.binding.Since = f.now.Add(-time.Minute)
	next.binding.Alias = "Replacement " + uuid.NewString()
	next.token = uuid.NewString()
	dbfx.Cleanup(t, "DELETE FROM team_runtime_login WHERE runtime_id=$1", f.primary.RuntimeID)
	dbfx.Cleanup(t, "DELETE FROM inbox_item WHERE workspace_id=$1 AND title='A team subscription needs sign-in' AND body=$2", testWorkspaceID, next.binding.Alias)
	useSharedQuota(f.registry(t))
	f.put(t, 204, f.report(3*time.Minute, 100))
	login := func(reader sharedQuotaFixture, want int) {
		t.Helper()
		useSharedQuota(reader.registry(t))
		r := newRequest(http.MethodPut, "/internal/team/v1/login", map[string]any{"worker": reader.binding.Worker, "generation": reader.binding.Generation, "status": "active", "observed_at": reader.now.Add(-5 * time.Second)})
		r.Header.Set("Authorization", "Bearer "+reader.token)
		testutil.Call(t, testHandler.ReportTeamLogin, r).Want(want)
	}
	login(next, 204)
	useSharedQuota(f.registry(t))
	if len(sharedQuotaSummary(t, testWorkspaceID)) != 0 {
		t.Error("retired quota is still visible after a new login")
	}
	f.put(t, 400, f.report(2*time.Minute, 90))
	conflict := next
	conflict.token = uuid.NewString()
	login(conflict, 409)
	conflict.put(t, 400, conflict.report(time.Second, 90))
	useSharedQuota(next.registry(t))
	current := next.report(time.Second, 40)
	next.put(t, 204, current)
	login(next, 204)
	next.check(t, current)
}

// Before the two collectors shared a fence a login could advance on its own.
func TestTeamLoginExistingRotation(t *testing.T) {
	for _, withProbe := range []bool{true, false} {
		name := "missing probe"
		if withProbe {
			name = "older probe"
		}
		t.Run(name, func(t *testing.T) {
			f := newSharedQuota(t)
			f.binding.LoginOwnerID = parseUUID(testUserID)
			useSharedQuota(f.registry(t))
			if withProbe {
				f.put(t, 204, f.report(3*time.Minute, 80))
			}
			next := f
			next.binding.Generation++
			next.binding.Since = f.now.Add(-time.Minute)
			next.token = uuid.NewString()
			next.binding.Alias = "Current " + uuid.NewString()
			dbfx.Cleanup(t, "DELETE FROM team_runtime_login WHERE runtime_id=$1", f.primary.RuntimeID)
			dbfx.Exec(t, `INSERT INTO team_runtime_login(workspace_id,runtime_id,owner_id,provider,generation,observed_at,expired)
              VALUES($1,$2,$3,$4,$5,$6,false)`, testWorkspaceID, f.primary.RuntimeID, testUserID, next.binding.Provider, next.binding.Generation, f.now.Add(-10*time.Second))
			if len(sharedQuotaSummary(t, testWorkspaceID)) != 0 {
				t.Error("stale reader exposed the previous registration")
			}
			f.put(t, 400, f.report(2*time.Minute, 90))
			useSharedQuota(next.registry(t))
			current := next.report(time.Second, 40)
			next.put(t, 204, current)
			next.check(t, current)
		})
	}
}
