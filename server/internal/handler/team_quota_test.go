package handler

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/teamquota"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func TestTeamQuotaSummary(t *testing.T) {
	const path = "/api/team/v1/quota"
	const ingest = "/internal/team/v1/quota/batch"
	token := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Second)
	member, _ := createEphemeralMember(t, testWorkspaceID, "quota-member", "member")
	var bindings []teamquota.Binding
	var reports []teamquota.Report
	used := 23.0
	for i, p := range []string{"claude", "claude", "claude", "codex", "codex", "agy"} {
		id := dbfx.Runtime(t, "Private machine", testutil.Cols{"provider": p})
		dbfx.Cleanup(t, "DELETE FROM team_quota_probe WHERE runtime_id=$1", id)
		worker := fmt.Sprintf("collector-%d", i)
		bindings = append(bindings, teamquota.Binding{WorkspaceID: parseUUID(testWorkspaceID), RuntimeID: parseUUID(id), Provider: p, Worker: worker, Generation: 2, Since: now.Add(-time.Hour), Alias: fmt.Sprintf("Subscription %d", i), Groups: []string{"Pro", "Flash"}, ShareSummary: true})
		groups := []string{""}
		if p == "agy" {
			groups = []string{"Pro", "Flash"}
		}
		for _, g := range groups {
			for _, kind := range []string{"session", "weekly"} {
				reports = append(reports, teamquota.Report{Worker: worker, Generation: 2, Sample: teamquota.Sample{Group: g, Kind: kind, UsedPercent: &used, ObservedAt: now.Add(-2 * time.Minute)}})
			}
		}
	}
	configure := func() {
		t.Helper()
		raw, err := json.Marshal([]any{map[string]any{"token_sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(token))), "bindings": bindings}})
		if err != nil {
			t.Fatal(err)
		}
		registry, err := teamquota.NewRegistry(raw)
		if err != nil {
			t.Fatal(err)
		}
		testHandler.TeamQuota = registry
	}
	original := testHandler.TeamQuota
	t.Cleanup(func() { testHandler.TeamQuota = original })
	configure()
	put := func(secret string, items []teamquota.Report) *testutil.Response {
		t.Helper()
		r := newRequest(http.MethodPut, ingest, map[string]any{"samples": items})
		r.Header.Set("Authorization", "Bearer "+secret)
		return testutil.Call(t, testHandler.ReportTeamQuota, r)
	}
	get := func(user, ws string) *testutil.Response {
		t.Helper()
		r := newRequestAs(user, http.MethodGet, path, nil)
		r.Header.Set("X-Workspace-ID", ws)
		return testutil.Call(t, testHandler.GetTeamQuota, r)
	}
	withFeatureFlag(t, testHandler, featureflags.TeamQuota, false)
	get(member, testWorkspaceID).Want(404)
	put(token, reports).Want(404)
	withFeatureFlag(t, testHandler, featureflags.TeamQuota, true)
	put(uuid.NewString(), reports).Want(401)
	put(token, reports).Want(204)
	old := reports[0]
	old.ObservedAt = now.Add(-3 * time.Minute)
	full := 100.0
	old.UsedPercent = &full
	put(token, []teamquota.Report{old}).Want(204)
	old.ObservedAt = now
	for _, mutate := range []func(*teamquota.Report){
		func(x *teamquota.Report) { x.Generation-- },
		func(x *teamquota.Report) { x.Worker = "foreign" },
		func(x *teamquota.Report) { x.Group = "unregistered" },
		func(x *teamquota.Report) { x.ObservedAt = now.Add(-2 * time.Hour) },
		func(x *teamquota.Report) { x.ObservedAt = now.Add(time.Hour) },
		func(x *teamquota.Report) { x.Source = "native" },
	} {
		invalid := old
		mutate(&invalid)
		put(token, []teamquota.Report{old, invalid}).Want(400)
	}
	id := uuidToString(bindings[0].RuntimeID)
	agentID := dbfx.Agent(t, "Private agent", id)
	task := dbfx.Task(t, agentID, testutil.Cols{"issue_id": dbfx.Issue(t, "Quota"), "runtime_id": id, "status": "running"})
	dbfx.Cleanup(t, "DELETE FROM runtime_rate_limit WHERE runtime_id=$1", id)
	reportRateLimits(t, task, map[string]any{"observed_at": now.Add(-time.Minute), "plan_type": "private-plan", "windows": []any{map[string]any{"kind": "session", "used_percent": 80}}}).Want(204)
	type summary struct {
		Subscriptions []quotaSubscription `json:"subscriptions"`
		Admin         bool                `json:"can_view_usage"`
	}
	read := func(user string) summary {
		t.Helper()
		text := get(user, testWorkspaceID).Want(200).Text()
		for _, private := range []string{token, id, "Private machine", "private-plan", "collector-", "runtime_id", "workspace_id", "credits", "source", "generation", "owner_id"} {
			if strings.Contains(text, private) {
				t.Fatalf("unexpected private field %q", private)
			}
		}
		var got summary
		dec := json.NewDecoder(strings.NewReader(text))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	check := func(user string, remaining float64, admin bool) {
		t.Helper()
		got := read(user)
		if got.Admin != admin || len(got.Subscriptions) != 6 || len(got.Subscriptions[5].Windows) != 4 {
			t.Fatalf("unexpected subscriptions: %+v", got)
		}
		w := got.Subscriptions[0].Windows[0]
		if w.RemainingPercent == nil || *w.RemainingPercent != remaining {
			t.Fatalf("unexpected session: %+v", w)
		}
	}
	check(member, 77, false)
	check(testUserID, 20, true)
	wantHiddenNativeQuota(t, nativeQuotaRead(t, testWorkspaceID, member, id))
	runtimeSharingPatch(t, id, member, map[string]any{"visibility": "public"}).Want(403)
	runtimeSharingPatch(t, id, testUserID, map[string]any{"shared_with": []string{member}}).Want(200)
	check(member, 20, false)
	runtimeSharingPatch(t, id, testUserID, map[string]any{"visibility": "private"}).Want(200)
	check(member, 77, false)
	wantHiddenNativeQuota(t, nativeQuotaRead(t, testWorkspaceID, member, id))
	// Native snapshots can report overage. It must not uncover a stale
	// healthy probe sample or expose the report to a former reader.
	for i, window := range []map[string]any{
		{"kind": "session", "used_percent": 105},
		{"kind": "session", "used_percent": 120, "status": "rejected"},
	} {
		reportRateLimits(t, task, map[string]any{
			"observed_at": now.Add(time.Duration(i-30) * time.Second), "windows": []any{window},
		}).Want(204)
		if w := read(testUserID).Subscriptions[0].Windows[0]; w.State != "exhausted" {
			t.Fatalf("native overage masked by probe: %+v", w)
		}
		check(member, 77, false)
	}
	other := dbfx.Workspace(t, "Elsewhere", "other-"+uuid.NewString()[:8])
	get(member, other).Want(404)
	dbfx.Member(t, other, member, "member")
	var empty summary
	get(member, other).Want(200).JSON(&empty)
	if len(empty.Subscriptions) != 0 {
		t.Fatal("returned another workspace's subscriptions")
	}
	pat := newRequest(http.MethodGet, path, nil)
	pat = pat.WithContext(middleware.WithPersonalAccessToken(pat.Context(), middleware.PATAuth{UserID: testUserID}))
	testutil.Call(t, testHandler.GetTeamQuota, pat).Want(403)
	bindings[0].ShareSummary = false
	bindings[0].Generation++
	bindings[0].Since = now
	configure()
	put(token, reports).Want(400)
	if len(read(member).Subscriptions) != 5 || len(read(testUserID).Subscriptions[0].Windows) != 0 {
		t.Fatal("previous account or revoked summary remained visible")
	}
}

func TestTeamQuotaNativeClockAndRejection(t *testing.T) {
	received := time.Now().UTC().Truncate(time.Second)
	snap := runtimeRateLimitSnapshot{ObservedAt: received.Add(2 * time.Minute), Status: "rejected", Windows: []runtimeRateLimitWindow{{Kind: "weekly"}}}
	for _, now := range []time.Time{received.Add(time.Second), received.Add(5 * time.Minute)} {
		windows := teamquota.Aggregate(appendNativeWindows(nil, snap, received, now), now)
		if len(windows) != 1 || windows[0].State != "exhausted" || !windows[0].ObservedAt.Equal(received) {
			t.Fatal(windows)
		}
	}
	snap.Windows = append(snap.Windows, runtimeRateLimitWindow{Kind: "session"})
	for _, w := range teamquota.Aggregate(appendNativeWindows(nil, snap, received, received), received) {
		if w.State != "unknown" {
			t.Fatal("ambiguous rejection spread across windows", w)
		}
	}
}
