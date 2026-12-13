package handler

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/teamquota"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func (f sharedQuotaFixture) reportNativeSession(t *testing.T, age time.Duration, used int) {
	t.Helper()
	id := f.primary.RuntimeID
	agent := dbfx.Agent(t, "Native reporter", id)
	task := dbfx.Task(t, agent, testutil.Cols{"issue_id": dbfx.Issue(t, "Native observation"), "runtime_id": id, "status": "running"})
	dbfx.Cleanup(t, "DELETE FROM runtime_rate_limit WHERE runtime_id=$1", id)
	reportRateLimits(t, task, map[string]any{
		"observed_at": f.now.Add(-age),
		"windows":     []any{map[string]any{"kind": "session", "used_percent": used}},
	}).Want(204)
}

func TestTeamQuotaRotationFence(t *testing.T) {
	for _, name := range []string{"fingerprint", "owner", "obsolete", "before_since", "at_since", "expired_native"} {
		t.Run(name, func(t *testing.T) {
			f := newSharedQuota(t)
			useSharedQuota(f.registry(t))
			// Probe expiry must not erase the persisted binding identity.
			f.put(t, 204, f.report(teamquota.MaxAge+time.Minute, 20))
			reader := f
			age := 2 * time.Minute
			want := f.primary
			hidden := true
			switch name {
			case "fingerprint":
				reader.token = uuid.NewString()
			case "owner":
				b := f.registry(t).Snapshot(f.binding.WorkspaceID)[0]
				err := testHandler.Queries.SaveTeamQuotaProbe(t.Context(), db.SaveTeamQuotaProbeParams{
					WorkspaceID: b.WorkspaceID, RuntimeID: b.RuntimeID, OwnerID: parseUUID(uuid.NewString()),
					Generation: b.Generation, BindingHash: b.Fingerprint[:], Samples: []byte("[]"),
				})
				if err != nil {
					t.Fatal(err)
				}
			case "obsolete":
				next := f
				next.binding.Generation++
				next.binding.Since = f.now.Add(-time.Minute)
				useSharedQuota(next.registry(t))
				next.put(t, 204, next.report(0, 20))
			case "before_since", "at_since":
				hidden = false
				reader.binding.Generation++
				reader.binding.Since = f.now.Add(-time.Minute)
				if name == "at_since" {
					age, want = time.Minute, f.backup
				}
			case "expired_native":
				hidden = false
				age = teamquota.MaxAge + time.Second
			}
			useSharedQuota(reader.registry(t))
			f.reportNativeSession(t, age, 100)
			if hidden {
				if len(sharedQuotaSummary(t, testWorkspaceID)) != 0 {
					t.Fatal("conflicting subscription exposed")
				}
				reader.put(t, 400, reader.report(0, 10))
			}
			task := f.assign(t, want)
			f.deliver(t, task, want, false)
		})
	}
}

func TestTeamQuotaRotationFenceHold(t *testing.T) {
	f := newSharedQuota(t)
	useSharedQuota(f.registry(t))
	waitBackupOffline(t, f.nativeFallbackFixture)
	f.put(t, 204, f.report(3*time.Minute, 100))
	task := f.assign(t, f.primary)
	assertWaitNotices(t, task.id, testUserID, 1)

	next := f
	next.binding.Generation++
	next.binding.Since = f.now.Add(-time.Minute)
	useSharedQuota(next.registry(t))
	next.put(t, 204, next.report(0, 25))
	useSharedQuota(f.registry(t))
	f.reportNativeSession(t, 2*time.Minute, 10)
	if got, err := testHandler.TaskService.ClaimTaskForRuntime(t.Context(), f.binding.RuntimeID); err != nil || got != nil {
		t.Fatalf("obsolete reader released hold: claimed=%v err=%v", got != nil, err)
	}
	useSharedQuota(next.registry(t))
	f.deliver(t, task, f.primary, false)
}

// Owner pinning applies before the first collector report as well as after
// rotation. A runtime with a new owner cannot represent the old subscription.
func TestTeamQuotaRegistrationOwnerBeforeProbe(t *testing.T) {
	for _, seeded := range []bool{false, true} {
		name := "first_report_pending"
		if seeded {
			name = "previous_generation"
		}
		t.Run(name, func(t *testing.T) {
			f := newSharedQuota(t)
			if seeded {
				useSharedQuota(f.registry(t))
				f.put(t, 204, f.report(3*time.Minute, 10))
				f.binding.Generation++
			}
			f.binding.LoginOwnerID = parseUUID(uuid.NewString())
			useSharedQuota(f.registry(t))
			f.reportNativeSession(t, time.Minute, 100)
			f.put(t, 400, f.report(0, 100))
			if got := sharedQuotaSummary(t, testWorkspaceID); len(got) != 0 {
				t.Errorf("published subscription for a different registered owner: %d", len(got))
			}
			task := f.assign(t, f.primary)
			f.deliver(t, task, f.primary, false)
		})
	}
}
