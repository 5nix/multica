package teamfallback

import "testing"

func TestIndependentTaskCursors(t *testing.T) {
	rows := []Candidate{
		{Row: Row{RuntimeID: "first", Model: "a"}, Authorized: true, Online: true, Exhausted: true},
		{Row: Row{RuntimeID: "second", Model: "b"}, Authorized: true, Online: true},
	}
	current, decision := Select(rows, 0)
	if current != 1 || decision != "dispatch" {
		t.Fatalf("first task got %d, %s", current, decision)
	}
	rows[0].Exhausted = false
	if i, d := Select(rows, 0); i != 0 || d != "dispatch" {
		t.Fatalf("new task got %d, %s", i, d)
	}
	if i, d := Select(rows, current); i != 1 || d != "dispatch" {
		t.Fatalf("existing task got %d, %s", i, d)
	}
}

func TestSelect(t *testing.T) {
	ready := Candidate{Authorized: true, Online: true}
	busy := Candidate{Authorized: true, Online: true, Busy: true}
	expired := Candidate{Authorized: true, Online: true, LoginExpired: true}
	offline := Candidate{Authorized: true}
	denied := Candidate{Online: true}
	for _, tc := range []struct {
		name         string
		rows         []Candidate
		start, index int
		decision     string
	}{
		{"unknown quota", []Candidate{ready, ready}, 0, 0, "dispatch"},
		{"busy before idle", []Candidate{busy, ready}, 0, 0, "queue"},
		{"skip unavailable", []Candidate{denied, offline, expired, busy, ready}, 0, 3, "queue"},
		{"all revoked", []Candidate{denied, denied}, 0, -1, "deny"},
		{"empty", nil, 0, -1, "deny"},
		{"await recovery", []Candidate{offline, expired, denied}, 0, -1, "wait"},
		{"no wrap", []Candidate{ready, offline}, 1, -1, "wait"},
		{"past last", []Candidate{ready}, 1, -1, "wait"},
		{"invalid cursor", []Candidate{ready}, -1, -1, "deny"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if i, d := Select(tc.rows, tc.start); i != tc.index || d != tc.decision {
				t.Fatalf("got (%d, %s), want (%d, %s)", i, d, tc.index, tc.decision)
			}
		})
	}
}

func TestAfterFailure(t *testing.T) {
	check := func(f Failure, want string) {
		t.Helper()
		if got := AfterFailure(f); got != want {
			t.Errorf("AfterFailure(%+v) = %s, want %s", f, got, want)
		}
	}
	for _, code := range []string{"agent_error.provider_quota_limit", "provider_quota_limit", "runtime_offline", "offline", "login_expired"} {
		check(Failure{Code: code, Stopped: true, WriterReleased: true}, "advance")
	}
	for _, code := range []string{"agent_error.provider_network", "agent_error.provider_server_error", "agent_error.provider_capacity_or_rate_limit"} {
		for retries, want := range []string{"retry", "retry", "advance"} {
			check(Failure{Code: code, Retries: retries, Stopped: true, WriterReleased: true}, want)
		}
	}
	for _, code := range []string{"agent_error.provider_auth_or_access", "runtime_access_denied", "runtime_access_revoked", "agent_error.missing_config", "agent_error.process_failure", "cancelled", "unknown"} {
		check(Failure{Code: code, Stopped: true, WriterReleased: true}, "stop")
	}
	for _, code := range []string{"offline", "agent_error.provider_network"} {
		check(Failure{Code: code, Stopped: true}, "pause")
		check(Failure{Code: code, WriterReleased: true}, "pause")
		check(Failure{Code: code, Stopped: true, WriterReleased: true, OutcomeUncertain: true}, "pause")
		check(Failure{Code: code, Stopped: true, WriterReleased: true, NoRetry: true}, "stop")
	}
}

func TestRecoveryRequiresMatchingOutage(t *testing.T) {
	offline := Candidate{Authorized: true}
	expired := Candidate{Authorized: true, Online: true, LoginExpired: true}
	exhausted := Candidate{Authorized: true, Online: true, Exhausted: true}
	for code, want := range map[string]Candidate{
		"runtime_offline":                  offline,
		"agent_error.provider_network":     offline,
		"login_expired":                    expired,
		"agent_error.provider_quota_limit": {},
	} {
		for _, node := range []Candidate{offline, expired, exhausted, {Authorized: true, Online: true, Busy: true}} {
			if unavailableFor(code, node) != (node == want) {
				t.Errorf("%s: %+v", code, node)
			}
		}
	}
}
