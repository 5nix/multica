package teamfallback

import (
	"reflect"
	"testing"
	"time"
)

func TestTeamFallbackChain(t *testing.T) {
	first := Row{"first", "one", "low"}
	second := Row{"second", "two", "high"}
	fresh := func() (*Chain, []Candidate) {
		return &Chain{Rows: []Row{first, second}}, []Candidate{{Row: first, Authorized: true, Online: true}, {Row: second, Authorized: true, Online: true}}
	}
	now := time.Unix(100, 0)
	step := func(t *testing.T, c *Chain, live []Candidate, kind string, f Failure, want string) {
		t.Helper()
		e := Event{Kind: kind, Failure: f}
		if n := len(c.Attempts); n > 0 {
			e.Generation = n
			e.RuntimeID = c.Attempts[n-1].Row.RuntimeID
		}
		if err := c.ApplyObserved(e, live, Observation{Now: now}); err != nil || c.State != want {
			t.Fatalf("%s: %+v, error %v, want %s", kind, c, err, want)
		}
	}
	run := func(t *testing.T, c *Chain, live []Candidate) {
		t.Helper()
		step(t, c, live, "claim", Failure{}, "claimed")
		step(t, c, live, "start", Failure{}, "running")
	}
	t.Run("retry budget belongs to row", func(t *testing.T) {
		c, live := fresh()
		step(t, c, live, "select", Failure{}, "ready")
		for n, want := range []Row{first, first, second, second} {
			run(t, c, live)
			state := "waiting"
			if n == 2 {
				state = "ready"
			}
			step(t, c, live, "failure", Failure{Code: "agent_error.provider_network", Retries: 99, Stopped: true, WriterReleased: true}, state)
			if state == "waiting" {
				delay := []time.Duration{time.Second, 2 * time.Second, 0, time.Second}[n]
				now = now.Add(delay - time.Nanosecond)
				step(t, c, live, "select", Failure{}, "waiting")
				if len(c.Attempts) != n+1 {
					t.Fatal(c)
				}
				now = now.Add(time.Nanosecond)
				step(t, c, live, "select", Failure{}, "ready")
			}
			if len(c.Attempts) != n+2 || c.Attempts[n+1].Row != want {
				t.Fatalf("retry %d: %+v", n, c)
			}
		}
	})
	t.Run("offline while queued then recovery", func(t *testing.T) {
		c, live := fresh()
		live[0].Busy = true
		step(t, c, live, "select", Failure{}, "queued")
		live[0].Online = false
		step(t, c, live, "select", Failure{}, "ready")
		live[0].Online = true
		live[0].Busy = false
		step(t, c, live, "select", Failure{}, "ready")
		if len(c.Attempts) != 2 || c.Attempts[1].Row != second {
			t.Fatal(c)
		}
		run(t, c, live)
		step(t, c, live, "failure", Failure{Code: "offline", Stopped: true, WriterReleased: true}, "waiting")
		live[1].Online = false
		step(t, c, live, "select", Failure{}, "waiting")
		live[1].Online = true
		step(t, c, live, "select", Failure{}, "ready")
		if c.Cursor != 1 {
			t.Fatal(c)
		}
	})
	t.Run("all unavailable", func(t *testing.T) {
		c, live := fresh()
		live[0].Exhausted = true
		live[1].Online = false
		step(t, c, live, "select", Failure{}, "waiting")
		step(t, c, live, "cancel", Failure{}, "cancelled")
		live[0].Exhausted = false
		if c.Apply(Event{Kind: "select"}, live) == nil || len(c.Attempts) != 0 {
			t.Fatal(c)
		}
		c, _ = fresh()
		live[0].Authorized = false
		live[1].Authorized = false
		step(t, c, live, "select", Failure{}, "denied")
	})
	t.Run("changed snapshot", func(t *testing.T) {
		c, live := fresh()
		step(t, c, live, "select", Failure{}, "ready")
		live[0].Row.Model = "changed"
		if c.Apply(Event{Kind: "claim", Generation: 1, RuntimeID: "first"}, live) == nil || c.State != "ready" {
			t.Fatal(c)
		}
	})
	for _, tc := range []struct {
		name  string
		f     Failure
		state string
	}{
		{"writer held", Failure{Code: "offline", Stopped: true}, "paused"},
		{"stop unknown", Failure{Code: "offline", WriterReleased: true}, "paused"},
		{"external outcome unknown", Failure{Code: "offline", Stopped: true, WriterReleased: true, OutcomeUncertain: true}, "paused"},
		{"no retry", Failure{Code: "offline", Stopped: true, WriterReleased: true, NoRetry: true}, "stopped"},
		{"access error", Failure{Code: "agent_error.provider_auth_or_access", Stopped: true, WriterReleased: true}, "stopped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, live := fresh()
			step(t, c, live, "select", Failure{}, "ready")
			run(t, c, live)
			step(t, c, live, "failure", tc.f, tc.state)
			for _, kind := range []string{"select", "reclaim", "start", "success", "failure"} {
				if c.Apply(Event{Kind: kind, RuntimeID: "first", Generation: 1, Failure: Failure{Code: "offline", Stopped: true, WriterReleased: true}}, live) == nil {
					t.Fatal(kind)
				}
			}
			if c.State != tc.state || !reflect.DeepEqual(c.Attempts, []Attempt{{Generation: 1, Row: first, Reason: tc.f.Code}}) {
				t.Fatal(c)
			}
		})
	}
}

func TestTeamFallbackCancellationOrder(t *testing.T) {
	for _, failureFirst := range []bool{false, true} {
		first, second := Row{RuntimeID: "first"}, Row{RuntimeID: "second"}
		live := []Candidate{{Row: first, Online: true, Authorized: true}, {Row: second, Online: true, Authorized: true}}
		c := Chain{Rows: []Row{first, second}, State: "running", Attempts: []Attempt{{Generation: 1, Row: first}}}
		e := Event{Kind: "failure", Generation: 1, RuntimeID: "first", Failure: Failure{Code: "offline", Stopped: true, WriterReleased: true}}
		want := 1
		if failureFirst {
			if err := c.Apply(e, live); err != nil {
				t.Fatal(err)
			}
			want++
		}
		if err := c.Apply(Event{Kind: "cancel"}, nil); err != nil {
			t.Fatal(err)
		}
		if c.Apply(e, live) == nil || c.State != "cancelled" || len(c.Attempts) != want {
			t.Fatal(c)
		}
	}
}

func TestFailureNeedsRecovery(t *testing.T) {
	row := Row{RuntimeID: "only"}
	for _, code := range []string{"offline", "provider_quota_limit", "login_expired", "agent_error.provider_network"} {
		t.Run(code, func(t *testing.T) {
			live := []Candidate{{Row: row, Authorized: true, Online: true}}
			c := Chain{Rows: []Row{row}, State: "running", Attempts: []Attempt{{Generation: 1, Row: row}}}
			if code == "agent_error.provider_network" {
				c.Retries = 2
				c.Attempts = []Attempt{{Generation: 1, Row: row, Reason: code}, {Generation: 2, Row: row, Reason: code}, {Generation: 3, Row: row}}
			}
			count := len(c.Attempts)
			if err := c.Apply(Event{Kind: "failure", Generation: count, RuntimeID: "only", Failure: Failure{Code: code, Stopped: true, WriterReleased: true}}, live); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 5; i++ {
				live[0].Busy = i%2 == 1
				if err := c.Apply(Event{Kind: "select"}, live); err != nil || c.State != "waiting" || len(c.Attempts) != count {
					t.Fatalf("poll %d: %+v, %v", i, c, err)
				}
			}
			cancelled := c
			if err := cancelled.Apply(Event{Kind: "cancel"}, nil); err != nil || cancelled.State != "cancelled" {
				t.Fatal(cancelled, err)
			}
			switch code {
			case "login_expired":
				live[0].LoginExpired = true
			case "provider_quota_limit":
				live[0].Exhausted = true
			default:
				live[0].Online = false
			}
			if err := c.Apply(Event{Kind: "select"}, live); err != nil || c.State != "waiting" {
				t.Fatal(c, err)
			}
			live[0] = Candidate{Row: row, Authorized: true, Online: true}
			obs := Observation{Now: time.Unix(100, 0)}
			if code == "agent_error.provider_network" {
				for _, generation := range []int{0, count} {
					obs.RecoveredGeneration = generation
					if err := c.ApplyObserved(Event{Kind: "select"}, live, obs); err != nil || c.State != "waiting" || len(c.Attempts) != count || c.Retries != 2 {
						t.Fatal(c, err)
					}
				}
				return
			}
			if code == "provider_quota_limit" {
				if err := c.Apply(Event{Kind: "select"}, live); err != nil || c.State != "waiting" {
					t.Fatal(c, err)
				}
				obs.RecoveredGeneration = count
			}
			if err := c.ApplyObserved(Event{Kind: "select"}, live, obs); err != nil || c.State != "ready" || len(c.Attempts) != count+1 || c.Retries != 0 {
				t.Fatal(c, err)
			}
			if err := c.Apply(Event{Kind: "cancel"}, nil); err != nil || c.State != "cancelled" {
				t.Fatal(c, err)
			}
		})
	}
}

func TestInvalidTransitionsAreAtomic(t *testing.T) {
	row := Row{RuntimeID: "only"}
	live := []Candidate{{Row: row, Authorized: true, Online: true}}
	for _, tc := range []struct {
		state, kind string
		cursor      int
		attempts    []Attempt
	}{
		{"queued", "select", 1, nil},
		{"ready", "select", 0, nil},
		{"claimed", "reclaim", 0, []Attempt{{Generation: 1, Row: row}}},
		{"running", "success", 0, []Attempt{{Generation: 1, Row: row, Reason: "offline"}}},
		{"running", "success", 0, []Attempt{{Generation: 1, Row: row, Reason: "agent_error.provider_network"}, {Generation: 2, Row: row}}},
		{"running", "success", 0, []Attempt{{Generation: 1, Row: row, Reason: "revoked"}, {Generation: 2, Row: row}}},
		{"running", "failure", 0, []Attempt{{Generation: 9, Row: row}, {Generation: 2, Row: row}}},
	} {
		c := Chain{Rows: []Row{row}, State: tc.state, Cursor: tc.cursor, Attempts: tc.attempts}
		before := c
		before.Attempts = append([]Attempt(nil), c.Attempts...)
		event := Event{Kind: tc.kind}
		if tc.kind != "select" {
			event.RuntimeID = "only"
			event.Generation = len(c.Attempts)
		}
		if err := c.Apply(event, live); err != ErrRejected || !reflect.DeepEqual(c, before) {
			t.Errorf("%s: %+v, %v", tc.kind, c, err)
		}
	}
}

func TestReclaimEvidenceAndGeneration(t *testing.T) {
	row := Row{RuntimeID: "node"}
	live := []Candidate{{Row: row, Online: true, Authorized: true}}
	c := Chain{Rows: []Row{row}, State: "claimed", Attempts: []Attempt{{Generation: 1, Row: row}}}
	e := Event{Kind: "reclaim", Generation: 1, RuntimeID: "node"}
	now := time.Unix(100, 0)
	for _, obs := range []Observation{{Now: now, Expired: true}, {Now: now, Undelivered: true}} {
		if c.ApplyObserved(e, live, obs) != ErrRejected || len(c.Attempts) != 1 {
			t.Fatal(c)
		}
	}
	obs := Observation{Now: now, Expired: true, Undelivered: true}
	if err := c.ApplyObserved(e, live, obs); err != nil || len(c.Attempts) != 2 {
		t.Fatal(c, err)
	}
	for _, kind := range []string{"reclaim", "start", "cancel", "select"} {
		e.Kind = kind
		if c.ApplyObserved(e, live, obs) != ErrRejected || c.State != "claimed" {
			t.Fatal(c)
		}
	}
	e.Generation = 2
	e.Kind = "start"
	if c.ApplyObserved(e, live, obs) != ErrRejected {
		t.Fatal(c)
	}
	if err := c.Apply(e, live); err != nil {
		t.Fatal(err)
	}
	e.Kind = "reclaim"
	if c.ApplyObserved(e, live, obs) != ErrRejected || c.State != "running" {
		t.Fatal(c)
	}
}

func TestConfirmedRecoveryIsGenerationBound(t *testing.T) {
	row := Row{RuntimeID: "node"}
	live := []Candidate{{Row: row, Authorized: true, Online: true}}
	c := Chain{Rows: []Row{row}, State: "waiting", Attempts: []Attempt{{Generation: 1, Row: row, Reason: "provider_quota_limit"}}}
	obs := Observation{Now: time.Unix(100, 0), RecoveredGeneration: 1}
	poll := Event{Kind: "select"}
	if err := c.ApplyObserved(poll, live, obs); err != nil || c.State != "ready" {
		t.Fatal(c, err)
	}
	for _, kind := range []string{"claim", "start", "failure"} {
		e := Event{Kind: kind, Generation: 2, RuntimeID: "node"}
		if kind == "failure" {
			e.Failure = Failure{Code: "provider_quota_limit", Stopped: true, WriterReleased: true}
		}
		if err := c.Apply(e, live); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.ApplyObserved(poll, live, obs); err != ErrRejected || c.State != "waiting" || len(c.Attempts) != 2 {
		t.Fatal(c, err)
	}
}

func auditChain(state string, rows ...Row) (*Chain, []Candidate) {
	c := &Chain{Rows: rows, State: state}
	if state != "" {
		c.Attempts = []Attempt{{Generation: 1, Row: rows[0]}}
	}
	live := make([]Candidate, len(rows))
	for i, row := range rows {
		live[i] = Candidate{Row: row, Authorized: true, Online: true}
	}
	return c, live
}

func TestReclaimRouting(t *testing.T) {
	first, second := Row{RuntimeID: "a"}, Row{RuntimeID: "b"}
	obs := Observation{Now: time.Unix(1, 0), Expired: true, Undelivered: true}
	for _, tc := range []struct {
		name, state string
		cursor      int
	}{
		{"offline", "ready", 1}, {"quota", "queued", 1}, {"busy", "queued", 0}, {"limit", "ready", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, live := auditChain("claimed", first, second)
			live[0].Online = tc.name != "offline"
			live[0].Exhausted = tc.name == "quota"
			live[1].Busy = tc.name == "quota"
			live[0].Busy = tc.name == "busy"
			e := Event{Kind: "reclaim", RuntimeID: "a", Generation: 1}
			if tc.name == "limit" {
				for ; e.Generation <= 2; e.Generation++ {
					if err := c.ApplyObserved(e, live, obs); err != nil || c.State != "claimed" {
						t.Fatal(c, err)
					}
				}
			}
			if err := c.ApplyObserved(e, live, obs); err != nil || c.State != tc.state || c.Cursor != tc.cursor || len(c.Attempts) != e.Generation+1 || !c.validHistory() {
				t.Fatal(c, err)
			}
		})
	}
}

func TestSelectedRevocation(t *testing.T) {
	for state, kind := range map[string]string{"waiting": "select", "claimed": "start", "ready": "claim", "running": "success", "queued": "select"} {
		t.Run(state, func(t *testing.T) {
			c, live := auditChain(state, Row{RuntimeID: "a"}, Row{RuntimeID: "b"})
			if state == "waiting" {
				c.Retries = 1
				c.RetryAt = time.Unix(5, 0)
				c.Attempts[0].Reason = "agent_error.provider_network"
			}
			live[0].Authorized = false
			cancelled := *c
			if err := cancelled.Apply(Event{Kind: "cancel"}, live); err != nil || cancelled.State != "cancelled" {
				t.Fatal(cancelled, err)
			}
			if err := c.ApplyObserved(Event{Kind: kind, Generation: 1, RuntimeID: "a"}, live, Observation{Now: time.Unix(1, 0)}); err != nil || c.State != "denied" || len(c.Attempts) != 1 {
				t.Fatal(c, err)
			}
		})
	}
}

func TestRuntimeModelRouting(t *testing.T) {
	a, b := Row{RuntimeID: "a", Model: "one"}, Row{RuntimeID: "a", Model: "two"}
	duplicate := a
	duplicate.ThinkingLevel = "high"
	c, live := auditChain("", a, duplicate)
	if err := c.Apply(Event{Kind: "select"}, live); err != ErrRejected || len(c.Attempts) != 0 {
		t.Error(c, err)
	}
	c, live = auditChain("", a, b)
	live[0].Exhausted = true
	if err := c.Apply(Event{Kind: "select"}, live); err != nil || c.State != "waiting" {
		t.Error(c, err)
	}
	c, live = auditChain("running", a, b)
	e := Event{Kind: "failure", Generation: 1, RuntimeID: "a", Failure: Failure{Code: "provider_quota_limit", Stopped: true, WriterReleased: true}}
	if err := c.Apply(e, live); err != nil || c.State != "waiting" {
		t.Error(c, err)
	}
	c, live = auditChain("running", a, Row{RuntimeID: "b"}, b)
	if err := c.Apply(e, live); err != nil || c.Cursor != 1 {
		t.Fatal(c, err)
	}
	live[1].Online = false
	if err := c.Apply(Event{Kind: "select"}, live); err != nil || c.State != "waiting" || len(c.Attempts) != 2 {
		t.Error(c, err)
	}
}

func TestRequestAttemptLimit(t *testing.T) {
	c, live := auditChain("ready", Row{RuntimeID: "a"})
	for i := 0; i < 32; i++ {
		live[0].Online = false
		if err := c.Apply(Event{Kind: "select"}, live); err != nil {
			t.Fatal(c, err)
		}
		if c.State == "paused" {
			break
		}
		live[0].Online = true
		if err := c.Apply(Event{Kind: "select"}, live); err != nil {
			t.Fatal(c, err)
		}
		if c.State == "paused" {
			break
		}
	}
	if c.State != "paused" || len(c.Attempts) != 32 || c.Apply(Event{Kind: "select"}, live) != ErrRejected {
		t.Fatal(c.State, len(c.Attempts))
	}
}

func TestReclaimLimitWithoutSuccessor(t *testing.T) {
	c, live := auditChain("claimed", Row{RuntimeID: "a"})
	obs := Observation{Now: time.Unix(1, 0), Expired: true, Undelivered: true}
	for i := 1; i <= 3; i++ {
		if err := c.ApplyObserved(Event{Kind: "reclaim", RuntimeID: "a", Generation: i}, live, obs); err != nil {
			t.Fatal(err)
		}
	}
	for _, online := range []bool{false, true} {
		live[0].Online = online
		if err := c.Apply(Event{Kind: "select"}, live); err != nil || c.State != "waiting" || len(c.Attempts) != 3 {
			t.Fatal(c, err)
		}
	}
}

func TestRuntimeQuotaAcrossPolls(t *testing.T) {
	a, b := Row{RuntimeID: "a", Model: "one"}, Row{RuntimeID: "a", Model: "two"}
	c, live := auditChain("", a, b)
	live[0].Online = false
	if err := c.Apply(Event{Kind: "select"}, live); err != nil || c.State != "ready" || c.Cursor != 1 {
		t.Fatal(c, err)
	}
	c, live = auditChain("", a, b)
	for _, exhausted := range []bool{true, false} {
		live[0].Exhausted = exhausted
		if err := c.Apply(Event{Kind: "select"}, live); err != nil || c.State != "waiting" || len(c.Attempts) != 0 {
			t.Fatal(c, err)
		}
	}
}

func TestRejectOverBudgetHistory(t *testing.T) {
	for _, reason := range []string{"undelivered", "agent_error.provider_network"} {
		row := Row{RuntimeID: "a"}
		c, live := auditChain("ready", row)
		for i := 1; i <= 3; i++ {
			c.Attempts[i-1].Reason = reason
			c.Attempts = append(c.Attempts, Attempt{Generation: i + 1, Row: row})
		}
		if err := c.Apply(Event{Kind: "claim", Generation: 4, RuntimeID: "a"}, live); err != ErrRejected || c.State != "ready" {
			t.Fatal(c, err)
		}
	}
}
