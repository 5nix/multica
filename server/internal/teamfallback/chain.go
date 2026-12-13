package teamfallback

import (
	"errors"
	"time"
)

// Chain is a simulation snapshot. Its attempts are never native queue entries.
// The adapter serializes transitions and supplies live eligibility in Rows order.
type Chain struct {
	Rows            []Row
	Cursor, Retries int
	State           string
	Attempts        []Attempt
	RetryAt         time.Time
	SawUnavailable  bool
}

type Attempt struct {
	Generation int
	RowIndex   int
	Row        Row
	Reason     string
}

type Event struct {
	Kind       string
	RuntimeID  string
	Generation int
	Failure    Failure
}

var ErrRejected = errors.New("invalid or stale simulated transition")

// Observation is supplied by the adapter under the request lock, never by a worker.
type Observation struct {
	Now                  time.Time
	Expired, Undelivered bool
	// A confirmed recovery for this request and failed attempt, even if
	// the outage occurred entirely between polls.
	RecoveredGeneration int
}

func (c *Chain) Apply(e Event, live []Candidate) error {
	return c.ApplyObserved(e, live, Observation{Now: time.Now()})
}

func (c *Chain) ApplyObserved(e Event, live []Candidate, obs Observation) error {
	if !c.validHistory() || obs.Now.IsZero() {
		return ErrRejected
	}
	if e.Generation != 0 || e.RuntimeID != "" {
		if e.Generation != len(c.Attempts) || e.Generation == 0 || e.RuntimeID != c.Rows[c.Cursor].RuntimeID {
			return ErrRejected
		}
	}
	if obs.RecoveredGeneration != 0 {
		if e.Kind != "select" || c.State != "waiting" || !c.RetryAt.IsZero() || obs.RecoveredGeneration != len(c.Attempts) ||
			c.Attempts[len(c.Attempts)-1].Reason == "unavailable" {
			return ErrRejected
		}
	}
	if e.Kind == "cancel" {
		switch c.State {
		case "queued", "ready", "claimed", "running", "waiting", "paused":
			c.State = "cancelled"
			return nil
		}
		return ErrRejected
	}
	if len(live) != len(c.Rows) {
		return ErrRejected
	}
	for i, row := range c.Rows {
		if row.RuntimeID == "" || live[i].Row != row {
			return ErrRejected
		}
	}
	if e.Kind == "select" {
		switch c.State {
		case "", "waiting", "queued", "ready":
			c.selectRow(live, obs)
			return nil
		}
		return ErrRejected
	}
	if e.Generation == 0 {
		return ErrRejected
	}
	a := &c.Attempts[len(c.Attempts)-1]
	node := live[c.Cursor]
	switch e.Kind {
	case "claim", "reclaim", "start":
		if !node.Authorized || !node.Online || node.Exhausted || node.LoginExpired || node.Busy {
			return ErrRejected
		}
		switch {
		case e.Kind == "claim" && c.State == "ready":
			c.State = "claimed"
		case e.Kind == "reclaim" && c.State == "claimed" && obs.Expired && obs.Undelivered:
			a.Reason = "undelivered"
			c.appendAttempt()
		case e.Kind == "start" && c.State == "claimed" && !obs.Expired:
			c.State = "running"
		default:
			return ErrRejected
		}
	case "success", "failure":
		if c.State != "running" {
			return ErrRejected
		}
		if !node.Authorized {
			c.State = "denied"
			a.Reason = "revoked"
			return nil
		}
		if e.Kind == "success" {
			c.State = "completed"
			return nil
		}
		a.Reason = e.Failure.Code
		e.Failure.Retries = c.Retries
		switch AfterFailure(e.Failure) {
		case "stop":
			c.State = "stopped"
		case "pause":
			c.State = "paused"
		case "advance":
			c.State = "waiting"
			c.selectRow(live, obs)
		case "retry":
			c.Retries++
			c.RetryAt = obs.Now.Add(retryDelay(c.Retries))
			c.State = "waiting"
		}
	default:
		return ErrRejected
	}
	return nil
}

func (c *Chain) appendAttempt() {
	c.Attempts = append(c.Attempts, Attempt{Generation: len(c.Attempts) + 1, RowIndex: c.Cursor, Row: c.Rows[c.Cursor]})
}

func (c *Chain) selectRow(live []Candidate, obs Observation) {
	previous := c.State
	if (previous == "queued" || previous == "ready") && !live[c.Cursor].Authorized {
		c.State = "denied"
		return
	}
	start := c.Cursor
	if previous == "waiting" && len(c.Attempts) > 0 {
		reason := c.Attempts[len(c.Attempts)-1].Reason
		if !c.RetryAt.IsZero() {
			if obs.Now.Before(c.RetryAt) {
				if _, decision := Select(live, start); decision == "deny" {
					c.State = "denied"
				}
				return
			}
		} else if reason != "unavailable" {
			// A healthy poll can predate the failure. Require an observed
			// outage followed by recovery, or move to a later row.
			c.SawUnavailable = c.SawUnavailable || unavailableFor(reason, live[start])
			if !c.SawUnavailable && obs.RecoveredGeneration == 0 {
				start++
			}
		}
	}
	i, decision := Select(live, start)
	if (previous == "ready" || previous == "queued") && i != c.Cursor {
		c.Attempts[len(c.Attempts)-1].Reason = "unavailable"
	}
	switch decision {
	case "deny":
		c.State = "denied"
	case "wait":
		c.State = "waiting"
	case "queue", "dispatch":
		if i != c.Cursor || c.SawUnavailable || obs.RecoveredGeneration != 0 {
			c.Retries = 0
		}
		if i != c.Cursor || (previous != "ready" && previous != "queued") {
			c.Cursor = i
			c.appendAttempt()
		}
		c.RetryAt = time.Time{}
		c.SawUnavailable = false
		c.State = "ready"
		if decision == "queue" {
			c.State = "queued"
		}
	}
}

func (c *Chain) validHistory() bool {
	if c.Cursor < 0 || c.Cursor >= len(c.Rows) || c.Retries < 0 || c.Retries > maxRetries {
		return false
	}
	if len(c.Attempts) == 0 {
		return c.Cursor == 0 && c.Retries == 0 && (c.State == "" || c.State == "waiting") && c.RetryAt.IsZero() && !c.SawUnavailable
	}
	// Reconstruct the retry budget so a stale counter cannot grant extra attempts.
	retries := 0
	for i, a := range c.Attempts {
		if a.RowIndex < 0 || a.RowIndex > c.Cursor || c.Rows[a.RowIndex] != a.Row || a.Generation != i+1 || a.Row.RuntimeID == "" {
			return false
		}
		if i == len(c.Attempts)-1 {
			break
		}
		next := c.Attempts[i+1].RowIndex
		if next < a.RowIndex {
			return false
		}
		sameRow := a.RowIndex == next
		switch a.Reason {
		case "undelivered":
			if !sameRow {
				return false
			}
		case "unavailable":
			// A queue recheck does not spend a retry.
		default:
			switch failureAction(a.Reason, retries) {
			case "stop":
				return false
			case "advance":
				retries = 0
			case "retry":
				retries++
			}
		}
		if !sameRow {
			retries = 0
		}
	}
	last := c.Attempts[len(c.Attempts)-1]
	if last.RowIndex != c.Cursor || c.State == "" {
		return false
	}
	if c.State == "waiting" {
		if !c.RetryAt.IsZero() {
			return c.Retries == retries+1 && !c.SawUnavailable && failureAction(last.Reason, retries) == "retry"
		}
		if last.Reason == "unavailable" {
			return c.Retries == retries && !c.SawUnavailable
		}
		return c.Retries == retries && failureAction(last.Reason, retries) == "advance"
	}
	return c.Retries == retries && c.RetryAt.IsZero() && !c.SawUnavailable && (last.Reason == "" || c.State == "paused")
}
