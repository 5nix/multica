package teamfallback

import "errors"

// Chain is a simulation snapshot. Its attempts are never native queue entries.
// The adapter serializes transitions and supplies live eligibility in Rows order.
type Chain struct {
	Rows            []Row
	Cursor, Retries int
	State           string
	Attempts        []Attempt
}

type Attempt struct {
	Generation int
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

// Apply must run under the logical request lock. Only the adapter can report
// an expired, undelivered claim. A running writer cannot be reclaimed.
func (c *Chain) Apply(e Event, live []Candidate) error {
	if e.Kind == "cancel" {
		switch c.State {
		case "queued", "ready", "claimed", "running", "waiting", "paused":
			c.State = "cancelled"
			return nil
		}
		return ErrRejected
	}
	if len(c.Rows) == 0 || len(live) != len(c.Rows) || c.Cursor < 0 || c.Cursor >= len(c.Rows) {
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
			c.selectRow(live)
			return nil
		}
		return ErrRejected
	}
	if len(c.Attempts) == 0 {
		return ErrRejected
	}
	a := &c.Attempts[len(c.Attempts)-1]
	node := live[c.Cursor]
	if a.Generation != len(c.Attempts) || e.Generation != a.Generation || e.RuntimeID != a.Row.RuntimeID || node.Row != a.Row {
		return ErrRejected
	}
	switch e.Kind {
	case "claim", "reclaim", "start":
		if !node.Authorized || !node.Online || node.Exhausted || node.LoginExpired || node.Busy {
			return ErrRejected
		}
		switch {
		case e.Kind == "claim" && c.State == "ready":
			c.State = "claimed"
		case e.Kind == "reclaim" && c.State == "claimed":
			a.Reason = "undelivered"
			c.appendAttempt()
		case e.Kind == "start" && c.State == "claimed":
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
			// If no later row is available, wait for recovery at or
			// beyond the last selected row, never an earlier preference.
			c.State = "waiting"
			c.Retries = 0
			if i, _ := Select(live, c.Cursor+1); i >= 0 {
				c.Cursor = i
				c.selectRow(live)
			}
		case "retry":
			c.Retries++
			c.State = "waiting"
			c.selectRow(live)
		}
	default:
		return ErrRejected
	}
	return nil
}

func (c *Chain) appendAttempt() {
	c.Attempts = append(c.Attempts, Attempt{Generation: len(c.Attempts) + 1, Row: c.Rows[c.Cursor]})
}

func (c *Chain) selectRow(live []Candidate) {
	previous := c.State
	if (previous == "queued" || previous == "ready") && !live[c.Cursor].Authorized {
		c.State = "denied"
		return
	}
	i, decision := Select(live, c.Cursor)
	switch decision {
	case "deny":
		c.State = "denied"
	case "wait":
		c.State = "waiting"
	case "queue", "dispatch":
		if i != c.Cursor {
			c.Retries = 0
		}
		if i != c.Cursor || (previous != "ready" && previous != "queued") {
			c.Cursor = i
			c.appendAttempt()
		}
		c.State = "ready"
		if decision == "queue" {
			c.State = "queued"
		}
	}
}
