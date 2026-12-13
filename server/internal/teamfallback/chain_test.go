package teamfallback

import (
	"reflect"
	"testing"
)

func TestTeamFallbackChain(t *testing.T) {
	first := Row{"first", "one", "low"}
	second := Row{"second", "two", "high"}
	fresh := func() (*Chain, []Candidate) {
		return &Chain{Rows: []Row{first, second}}, []Candidate{{Row: first, Authorized: true, Online: true}, {Row: second, Authorized: true, Online: true}}
	}
	step := func(t *testing.T, c *Chain, live []Candidate, kind string, f Failure, want string) {
		t.Helper()
		e := Event{Kind: kind, Failure: f}
		if n := len(c.Attempts); n > 0 {
			e.Generation = n
			e.RuntimeID = c.Attempts[n-1].Row.RuntimeID
		}
		if err := c.Apply(e, live); err != nil || c.State != want {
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
			step(t, c, live, "failure", Failure{Code: "agent_error.provider_network", Retries: 99, Stopped: true, WriterReleased: true}, "ready")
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
