package handler

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/multica-ai/multica/server/internal/teamfallback"
	"github.com/multica-ai/multica/server/internal/testutil"
)

// Only the initial assignment uses the real handler. All later attempts,
// eligibility changes and claims are simulations in a test-owned schema.
type fallbackSimulation struct {
	schema, workspace, agent, task string
	now                            time.Time
}

func newFallbackSimulation(t *testing.T) (fallbackSimulation, []teamfallback.Candidate) {
	t.Helper()
	s := fallbackSimulation{now: time.Unix(100, 0), schema: pgx.Identifier{"fallback_" + uuid.NewString()}.Sanitize(), workspace: testWorkspaceID}
	dbfx.Exec(t, "CREATE SCHEMA "+s.schema)
	t.Cleanup(func() {
		if _, err := testPool.Exec(context.Background(), "DROP SCHEMA "+s.schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	dbfx.Exec(t, `CREATE TABLE `+s.schema+`.requests (
		task uuid PRIMARY KEY, workspace uuid NOT NULL, agent uuid NOT NULL,
		snapshot jsonb NOT NULL, expired boolean NOT NULL DEFAULT false, delivered boolean NOT NULL DEFAULT false)`)
	dbfx.Exec(t, `CREATE TABLE `+s.schema+`.nodes (
		workspace uuid, agent uuid, runtime uuid, authorized boolean NOT NULL,
		online boolean NOT NULL, busy boolean NOT NULL, exhausted boolean NOT NULL, recovered boolean NOT NULL,
		holder uuid, generation integer, PRIMARY KEY (workspace, agent, runtime))`)
	first := dbfx.Runtime(t, "Simulated primary")
	second := dbfx.Runtime(t, "Simulated alternate")
	s.agent = dbfx.Agent(t, "Simulated routing", first, testutil.Cols{"model": "one", "thinking_level": "low", "max_concurrent_tasks": 2})
	nodes := []teamfallback.Candidate{
		{Row: teamfallback.Row{RuntimeID: first, Model: "one", ThinkingLevel: "low"}, Authorized: true, Online: true},
		{Row: teamfallback.Row{RuntimeID: second, Model: "two", ThinkingLevel: "high"}, Authorized: true, Online: true},
	}
	for _, n := range nodes {
		s.setNode(t, n)
	}
	return s, nodes
}

func (s fallbackSimulation) setNode(t *testing.T, n teamfallback.Candidate) {
	t.Helper()
	dbfx.Exec(t, `INSERT INTO `+s.schema+`.nodes (workspace,agent,runtime,authorized,online,busy,exhausted,recovered) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
		ON CONFLICT (workspace,agent,runtime) DO UPDATE SET authorized=excluded.authorized,
		online=excluded.online,busy=excluded.busy,exhausted=excluded.exhausted,recovered=excluded.recovered`,
		s.workspace, s.agent, n.Row.RuntimeID, n.Authorized, n.Online, n.Busy, n.Exhausted, n.QuotaRecovered)
}

func (s fallbackSimulation) assign(t *testing.T, title string) fallbackSimulation {
	t.Helper()
	issue := createIssueForTest(t, map[string]any{"title": title, "status": "todo", "assignee_type": "agent", "assignee_id": s.agent})
	dbfx.Cleanup(t, `DELETE FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2`, issue.ID, s.agent)
	if taskCountFor(t, issue.ID, s.agent) != 1 {
		t.Fatal("expected one native task")
	}
	dbfx.QueryRow(t, `SELECT q.id FROM agent_task_queue q JOIN issue i ON i.id=q.issue_id
		JOIN agent a ON a.id=q.agent_id AND a.workspace_id=i.workspace_id
		WHERE i.workspace_id=$1 AND i.id=$2 AND a.id=$3 AND q.runtime_id=a.runtime_id
		AND i.assignee_type='agent' AND i.assignee_id=a.id AND q.status='queued'`,
		s.workspace, issue.ID, s.agent).Scan(&s.task)
	return s
}

// An insert conflict is a replay of the native task. Lock and read the
// committed snapshot without replacing its configuration or selecting again.
func (s fallbackSimulation) apply(ctx context.Context, e teamfallback.Event, rows ...teamfallback.Row) (teamfallback.Chain, error) {
	var c teamfallback.Chain
	err := pgx.BeginFunc(ctx, testPool, func(tx pgx.Tx) error {
		inserted := false
		if e.Kind == "init" && len(rows) > 0 {
			tag, err := tx.Exec(ctx, `INSERT INTO `+s.schema+`.requests (task,workspace,agent,snapshot)
				SELECT q.id,a.workspace_id,a.id,$4::jsonb FROM agent_task_queue q
				JOIN agent a ON a.id=q.agent_id JOIN issue i ON i.id=q.issue_id AND i.workspace_id=a.workspace_id
				WHERE q.id=$1 AND a.workspace_id=$2 AND a.id=$3 AND q.status='queued'
				AND q.runtime_id=a.runtime_id AND a.runtime_id=$5 AND a.model=$6 AND a.thinking_level=$7
				ON CONFLICT (task) DO NOTHING`, s.task, s.workspace, s.agent, teamfallback.Chain{Rows: rows},
				rows[0].RuntimeID, rows[0].Model, rows[0].ThinkingLevel)
			if err != nil {
				return err
			}
			inserted = tag.RowsAffected() == 1
		}
		var expired, delivered bool
		if err := tx.QueryRow(ctx, `SELECT snapshot,expired,delivered FROM `+s.schema+`.requests
			WHERE task=$1 AND workspace=$2 AND agent=$3 FOR UPDATE`, s.task, s.workspace, s.agent).Scan(&c, &expired, &delivered); err != nil {
			return err
		}
		if e.Kind == "read" || (e.Kind == "init" && !inserted) {
			return nil
		}
		if inserted {
			e.Kind = "select"
		}
		// Lock the request first, then each distinct runtime in stable order,
		// independent of the candidate order in the request snapshot.
		ids := make([]string, len(c.Rows))
		for i, row := range c.Rows {
			ids[i] = row.RuntimeID
		}
		slices.Sort(ids)
		nodes := make(map[string]teamfallback.Candidate)
		for _, id := range slices.Compact(ids) {
			var n teamfallback.Candidate
			err := tx.QueryRow(ctx, `SELECT authorized,online,
				busy OR (holder IS NOT NULL AND holder <> $4),exhausted,recovered FROM `+s.schema+`.nodes
				WHERE workspace=$1 AND agent=$2 AND runtime=$3 FOR UPDATE`,
				s.workspace, s.agent, id, s.task).Scan(&n.Authorized, &n.Online, &n.Busy, &n.Exhausted, &n.QuotaRecovered)
			if e.Kind == "cancel" && errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			nodes[id] = n
		}
		live := make([]teamfallback.Candidate, len(c.Rows))
		for i, row := range c.Rows {
			live[i] = nodes[row.RuntimeID]
			live[i].Row = row
		}
		oldState, generation := c.State, len(c.Attempts)
		runtime := c.Rows[c.Cursor].RuntimeID
		// Recheck the same attempt if another request won the last slot.
		if e.Kind == "claim" && oldState == "ready" && e.Generation == generation && e.RuntimeID == runtime {
			if i, decision := teamfallback.Select(live, c.Cursor); i == c.Cursor && decision == "queue" {
				e.Kind = "select"
			}
		}
		if err := c.ApplyObserved(e, live, teamfallback.Observation{Now: s.now, Expired: expired, Undelivered: !delivered}); err != nil {
			return err
		}
		// An undelivered claim can be fenced immediately. Cancellation alone
		// cannot prove that a delivered writer has stopped.
		undelivered := oldState == "claimed" && !delivered && c.State != "claimed" && c.State != "running"
		finished := oldState == "running" && e.Generation == generation && e.RuntimeID == runtime &&
			(e.Kind == "success" || e.Kind == "failure" && e.Failure.Stopped && e.Failure.WriterReleased && !e.Failure.OutcomeUncertain)
		if undelivered || finished {
			if _, err := tx.Exec(ctx, `UPDATE `+s.schema+`.nodes SET holder=NULL,generation=NULL
				WHERE workspace=$1 AND agent=$2 AND runtime=$3 AND holder=$4 AND generation=$5`,
				s.workspace, s.agent, runtime, s.task, generation); err != nil {
				return err
			}
		}
		if c.State == "claimed" || c.State == "running" {
			tag, err := tx.Exec(ctx, `UPDATE `+s.schema+`.nodes SET holder=$4,generation=$5
				WHERE workspace=$1 AND agent=$2 AND runtime=$3 AND
				(($6 AND holder IS NULL) OR (holder=$4 AND generation=$7))`,
				s.workspace, s.agent, c.Rows[c.Cursor].RuntimeID, s.task, len(c.Attempts), e.Kind == "claim", generation)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return teamfallback.ErrRejected
			}
		}
		_, err := tx.Exec(ctx, `UPDATE `+s.schema+`.requests SET snapshot=$2,expired=false,delivered=$5 WHERE task=$1 AND workspace=$3 AND agent=$4`, s.task, c, s.workspace, s.agent, c.State == "running")
		return err
	})
	if err != nil {
		return teamfallback.Chain{}, err
	}
	return c, nil
}

func (s fallbackSimulation) expect(t *testing.T, e teamfallback.Event, state string, count int, rows ...teamfallback.Row) teamfallback.Chain {
	t.Helper()
	c, err := s.apply(t.Context(), e, rows...)
	if err != nil || c.State != state || len(c.Attempts) != count {
		t.Fatalf("%s: %+v, %v, want %s with %d attempts", e.Kind, c, err, state, count)
	}
	return c
}

func (s fallbackSimulation) reject(t *testing.T, e teamfallback.Event) {
	t.Helper()
	if _, err := s.apply(t.Context(), e); !errors.Is(err, teamfallback.ErrRejected) && !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("%s: expected rejection, got %v", e.Kind, err)
	}
}

func (s fallbackSimulation) race(t *testing.T, events []teamfallback.Event, rows ...teamfallback.Row) int {
	t.Helper()
	start := make(chan struct{})
	results := make(chan error, len(events))
	for _, e := range events {
		go func() {
			<-start
			_, err := s.apply(t.Context(), e, rows...)
			results <- err
		}()
	}
	close(start)
	ok := 0
	for range events {
		if err := <-results; err == nil {
			ok++
		} else if !errors.Is(err, teamfallback.ErrRejected) {
			t.Error(err)
		}
	}
	return ok
}

func TestTeamFallbackIssue(t *testing.T) {
	s, nodes := newFallbackSimulation(t)
	first, second := nodes[0].Row, nodes[1].Row
	a := s.assign(t, "First routing request")
	init := teamfallback.Event{Kind: "init"}
	read := teamfallback.Event{Kind: "read"}
	selectRow := teamfallback.Event{Kind: "select"}
	nodes[0].Busy = true
	s.setNode(t, nodes[0])
	if a.race(t, []teamfallback.Event{init, init}, first, second) != 2 {
		t.Fatal("duplicate initialization failed")
	}
	if c := a.expect(t, read, "queued", 1); c.Attempts[0].Row != first {
		t.Fatal(c)
	}
	claim := teamfallback.Event{Kind: "claim", Generation: 1, RuntimeID: first.RuntimeID}
	a.reject(t, claim)
	nodes[0].Busy = false
	s.setNode(t, nodes[0])
	a.expect(t, selectRow, "ready", 1)
	for _, field := range []string{"workspace", "agent", "task", "runtime", "generation"} {
		bad, event := a, claim
		switch field {
		case "workspace":
			bad.workspace = uuid.NewString()
		case "agent":
			bad.agent = uuid.NewString()
		case "task":
			bad.task = uuid.NewString()
		case "runtime":
			event.RuntimeID = second.RuntimeID
		case "generation":
			event.Generation++
		}
		bad.reject(t, event)
	}
	if a.race(t, []teamfallback.Event{claim, claim}) != 1 {
		t.Fatal("claim did not serialize")
	}
	start := claim
	start.Kind = "start"
	a.expect(t, start, "running", 1)
	failure := claim
	failure.Kind = "failure"
	failure.Failure = teamfallback.Failure{Code: "agent_error.provider_quota_limit", Stopped: true, WriterReleased: true}
	nodes[0].Exhausted = true
	s.setNode(t, nodes[0])
	if a.race(t, []teamfallback.Event{failure, failure}) != 1 {
		t.Fatal("duplicate successor")
	}
	nodes[0].Exhausted = false
	s.setNode(t, nodes[0])
	b := s.assign(t, "Second routing request")
	if b.task == a.task {
		t.Fatal("native requests collided")
	}
	if c := b.expect(t, init, "ready", 1, first, second); c.Attempts[0].Row != first {
		t.Fatal(c)
	}
	changed := second
	changed.Model = "edited"
	if c := a.expect(t, init, "ready", 2, first, changed); c.Rows[1] != second || c.Attempts[1].Row != second {
		t.Fatal(c)
	}
	a.expect(t, selectRow, "ready", 2)
	alternate := teamfallback.Event{Kind: "claim", RuntimeID: second.RuntimeID, Generation: 2}
	a.reject(t, teamfallback.Event{Kind: "claim", RuntimeID: first.RuntimeID, Generation: 2})
	a.expect(t, alternate, "claimed", 2)
	reclaim := alternate
	reclaim.Kind = "reclaim"
	a.reject(t, reclaim)
	dbfx.Exec(t, "UPDATE "+s.schema+".requests SET expired=true WHERE task=$1", a.task)
	dbfx.Exec(t, "UPDATE "+s.schema+".requests SET delivered=true WHERE task=$1", a.task)
	a.reject(t, reclaim)
	dbfx.Exec(t, "UPDATE "+s.schema+".requests SET delivered=false WHERE task=$1", a.task)
	if c := a.expect(t, reclaim, "claimed", 3); c.Attempts[2].Row != second {
		t.Fatal(c)
	}
	a.reject(t, reclaim)
	alternate.Kind = "start"
	a.reject(t, alternate)
	alternate.Generation = 3
	a.expect(t, alternate, "running", 3)
	a.reject(t, failure)
	alternate.Kind = "success"
	a.expect(t, alternate, "completed", 3)
	a.reject(t, alternate)

	nodes[0].Authorized = false
	s.setNode(t, nodes[0])
	b.expect(t, claim, "denied", 1)
	b.reject(t, selectRow)
	var original teamfallback.Row
	dbfx.QueryRow(t, "SELECT runtime_id,model,thinking_level FROM agent WHERE id=$1 AND workspace_id=$2", s.agent, s.workspace).Scan(&original.RuntimeID, &original.Model, &original.ThinkingLevel)
	var total, unchanged int
	dbfx.QueryRow(t, `SELECT count(*),count(*) FILTER(WHERE runtime_id=$2 AND status='queued') FROM agent_task_queue WHERE agent_id=$1`, s.agent, first.RuntimeID).Scan(&total, &unchanged)
	if original != first || total != 2 || unchanged != 2 {
		t.Fatalf("native state changed: %+v, %d/%d", original, unchanged, total)
	}
}

func TestTeamFallbackCancelRace(t *testing.T) {
	s, nodes := newFallbackSimulation(t)
	s = s.assign(t, "Concurrent cancellation")
	first, second := nodes[0].Row, nodes[1].Row
	init := teamfallback.Event{Kind: "init"}
	s.expect(t, init, "ready", 1, first, second)
	e := teamfallback.Event{Kind: "claim", Generation: 1, RuntimeID: first.RuntimeID}
	s.expect(t, e, "claimed", 1)
	e.Kind = "start"
	s.expect(t, e, "running", 1)
	e.Kind = "failure"
	e.Failure = teamfallback.Failure{Code: "offline", Stopped: true, WriterReleased: true}
	cancel := teamfallback.Event{Kind: "cancel"}
	// Either cancellation wins immediately, or it cancels the one successor.
	commits := s.race(t, []teamfallback.Event{cancel, e, e})
	if commits < 1 || commits > 2 {
		t.Fatalf("committed %d transitions", commits)
	}
	c := s.expect(t, init, "cancelled", commits, first, second)
	if commits == 2 && c.Attempts[1].Row != second {
		t.Fatal(c)
	}
	s.reject(t, e)
	e.Kind = "success"
	s.reject(t, e)
	s.reject(t, teamfallback.Event{Kind: "claim", Generation: 2, RuntimeID: second.RuntimeID})
	s.reject(t, teamfallback.Event{Kind: "select"})
	s.expect(t, teamfallback.Event{Kind: "read"}, "cancelled", commits)
}

func TestTeamFallbackTransitions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure teamfallback.Failure
		state   string
		count   int
	}{
		{"offline", teamfallback.Failure{Code: "offline", Stopped: true, WriterReleased: true}, "ready", 2},
		{"temporary", teamfallback.Failure{Code: "agent_error.provider_network", Stopped: true, WriterReleased: true}, "ready", 4},
		{"not stopped", teamfallback.Failure{Code: "offline", WriterReleased: true}, "paused", 1},
		{"writer held", teamfallback.Failure{Code: "offline", Stopped: true}, "paused", 1},
		{"uncertain", teamfallback.Failure{Code: "offline", Stopped: true, WriterReleased: true, OutcomeUncertain: true}, "paused", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, nodes := newFallbackSimulation(t)
			first, second := nodes[0].Row, nodes[1].Row
			req := s.assign(t, "Routing "+tc.name)
			req.expect(t, teamfallback.Event{Kind: "init"}, "ready", 1, first, second)
			for generation := 1; ; generation++ {
				e := teamfallback.Event{Kind: "claim", RuntimeID: first.RuntimeID, Generation: generation}
				req.expect(t, e, "claimed", generation)
				e.Kind = "start"
				req.expect(t, e, "running", generation)
				e.Kind = "failure"
				e.Failure = tc.failure
				if generation+1 < tc.count {
					waiting := req.expect(t, e, "waiting", generation)
					poll := teamfallback.Event{Kind: "select"}
					req.now = waiting.RetryAt.Add(-time.Nanosecond)
					req.expect(t, poll, "waiting", generation)
					req.now = waiting.RetryAt
					c := req.expect(t, poll, "ready", generation+1)
					if c.Attempts[generation].Row != first {
						t.Fatal(c)
					}
					continue
				}
				c := req.expect(t, e, tc.state, tc.count)
				if tc.count > 1 && c.Attempts[tc.count-1].Row != second {
					t.Fatal(c)
				}
				req.reject(t, e)
				req.expect(t, teamfallback.Event{Kind: "read"}, tc.state, tc.count)
				want := "ready"
				if tc.state == "paused" {
					req.expect(t, teamfallback.Event{Kind: "cancel"}, "cancelled", tc.count)
					want = "queued"
				}
				s.assign(t, "Next request").expect(t, teamfallback.Event{Kind: "init"}, want, 1, first, second)
				break
			}
		})
	}
}

func TestTeamFallbackCapacityDeliveredCancel(t *testing.T) {
	s, nodes := newFallbackSimulation(t)
	first := nodes[0].Row
	a := s.assign(t, "Delivered claim")
	init := teamfallback.Event{Kind: "init"}
	a.expect(t, init, "ready", 1, first)
	a.expect(t, teamfallback.Event{Kind: "claim", Generation: 1, RuntimeID: first.RuntimeID}, "claimed", 1)
	dbfx.Exec(t, "UPDATE "+s.schema+".requests SET expired=true,delivered=true WHERE task=$1", a.task)
	a.reject(t, teamfallback.Event{Kind: "reclaim", Generation: 1, RuntimeID: first.RuntimeID})
	a.expect(t, teamfallback.Event{Kind: "cancel"}, "cancelled", 1)
	s.assign(t, "Waiting for writer").expect(t, init, "queued", 1, first)
}

func TestTeamFallbackCapacityReclaim(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		count       int
	}{
		{"revoked", "denied", 1},
		{"busy", "queued", 2},
		{"offline", "ready", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, nodes := newFallbackSimulation(t)
			first, second := nodes[0].Row, nodes[1].Row
			a := s.assign(t, "Expired claim")
			init := teamfallback.Event{Kind: "init"}
			a.expect(t, init, "ready", 1, first, second)
			e := teamfallback.Event{Kind: "claim", Generation: 1, RuntimeID: first.RuntimeID}
			a.expect(t, e, "claimed", 1)
			dbfx.Exec(t, "UPDATE "+s.schema+".requests SET expired=true WHERE task=$1", a.task)
			n := nodes[0]
			n.Authorized = tc.name != "revoked"
			n.Online = tc.name != "offline"
			n.Busy = tc.name == "busy"
			s.setNode(t, n)
			e.Kind = "reclaim"
			a.expect(t, e, tc.state, tc.count)
			s.setNode(t, nodes[0])
			b := s.assign(t, "Released capacity")
			b.expect(t, init, "ready", 1, first, second)
			e.Kind = "claim"
			b.expect(t, e, "claimed", 1)
			e.Kind = "start"
			a.reject(t, e)
		})
	}
}

func TestTeamFallbackCapacity(t *testing.T) {
	s, nodes := newFallbackSimulation(t)
	first, second := nodes[0].Row, nodes[1].Row
	init := teamfallback.Event{Kind: "init"}
	claim := teamfallback.Event{Kind: "claim", RuntimeID: first.RuntimeID, Generation: 1}
	poll := teamfallback.Event{Kind: "select"}
	a, b := s.assign(t, "Capacity A"), s.assign(t, "Capacity B")
	a.expect(t, init, "ready", 1, first, second)
	b.expect(t, init, "ready", 1, first, second)
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, req := range []fallbackSimulation{a, b} {
		go func() {
			<-start
			_, err := req.apply(t.Context(), claim)
			results <- err
		}()
	}
	close(start)
	for range 2 {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	read := teamfallback.Event{Kind: "read"}
	if c, err := a.apply(t.Context(), read); err != nil {
		t.Fatal(err)
	} else if c.State == "queued" {
		a, b = b, a
	}
	a.expect(t, read, "claimed", 1)
	if c := b.expect(t, read, "queued", 1); c.Attempts[0].Row != first {
		t.Fatal(c)
	}
	dbfx.Exec(t, "UPDATE "+s.schema+".requests SET expired=true WHERE task=$1", a.task)
	reclaim := claim
	reclaim.Kind = "reclaim"
	a.expect(t, reclaim, "claimed", 2)
	run := claim
	run.Kind = "start"
	a.reject(t, run)
	b.expect(t, poll, "queued", 1)
	run.Generation = 2
	a.expect(t, run, "running", 2)
	b.expect(t, poll, "queued", 1)
	done := run
	done.Kind = "success"
	a.expect(t, done, "completed", 2)
	b.expect(t, poll, "ready", 1)
	b.expect(t, claim, "claimed", 1)
	a.reject(t, done)
	c := s.assign(t, "Capacity after stale callback")
	c.expect(t, init, "queued", 1, first, second)
	b.expect(t, teamfallback.Event{Kind: "cancel"}, "cancelled", 1)
	c.expect(t, poll, "ready", 1)
	c.expect(t, claim, "claimed", 1)
	run.Generation = 1
	c.expect(t, run, "running", 1)
	c.expect(t, teamfallback.Event{Kind: "cancel"}, "cancelled", 1)
	s.assign(t, "Unconfirmed writer").expect(t, init, "queued", 1, first, second)
}

func TestTeamFallbackPreflightRecovery(t *testing.T) {
	s, nodes := newFallbackSimulation(t)
	req := s.assign(t, "Preflight recovery")
	first, second := nodes[0].Row, nodes[1].Row
	for i := range nodes {
		nodes[i].Exhausted = true
		s.setNode(t, nodes[i])
	}
	req.expect(t, teamfallback.Event{Kind: "init"}, "waiting", 0, first, second)
	poll := teamfallback.Event{Kind: "select"}
	// An expired reading leaves the last confirmed block in place.
	nodes[0].Exhausted = false
	s.setNode(t, nodes[0])
	req.expect(t, poll, "waiting", 0)
	nodes[1].QuotaRecovered = true
	s.setNode(t, nodes[1])
	req.expect(t, poll, "waiting", 0)
	nodes[1].Exhausted = false
	s.setNode(t, nodes[1])
	c := req.expect(t, poll, "ready", 1)
	if c.Attempts[0].Row != second {
		t.Fatal(c)
	}
	nodes[0].QuotaRecovered = true
	s.setNode(t, nodes[0])
	if c := req.expect(t, poll, "ready", 1); c.Attempts[0].Row != second {
		t.Fatal(c)
	}
}
