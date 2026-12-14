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
	// A missing sample cannot clear confirmed exhaustion across model rows.
	ExhaustedRuntimes map[string]bool `json:",omitempty"`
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
	if len(c.Attempts) > 0 && !live[c.Cursor].Authorized {
		switch c.State {
		case "waiting", "ready", "queued", "claimed", "running":
			c.State = "denied"
			a := &c.Attempts[len(c.Attempts)-1]
			if a.Reason == "" {
				a.Reason = "revoked"
			}
			return nil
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
	case "reclaim":
		if c.State != "claimed" || !obs.Expired || !obs.Undelivered {
			return ErrRejected
		}
		a.Reason = "undelivered"
		c.State = "waiting"
		c.selectRow(live, obs)
		if c.State == "ready" && c.Cursor == a.RowIndex {
			c.State = "claimed"
		}
	case "claim", "start":
		if !node.Online || exhaustedRuntimes(live)[node.Row.RuntimeID] || c.ExhaustedRuntimes[node.Row.RuntimeID] || node.LoginExpired || node.Busy {
			return ErrRejected
		}
		switch {
		case e.Kind == "claim" && c.State == "ready":
			c.State = "claimed"
		case e.Kind == "start" && c.State == "claimed" && !obs.Expired:
			c.State = "running"
		default:
			return ErrRejected
		}
	case "success", "failure":
		if c.State != "running" {
			return ErrRejected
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
			if len(c.Attempts) == maxAttempts {
				c.State = "paused"
				return nil
			}
			c.observeQuota(live, "")
			c.Retries++
			c.RetryAt = obs.Now.Add(retryDelay(c.Retries))
			c.State = "waiting"
		}
	default:
		return ErrRejected
	}
	return nil
}

// A live exhaustion report takes precedence over a recovery observation.
func (c *Chain) observeQuota(live []Candidate, recovered string) {
	blocked := exhaustedRuntimes(live)
	available := make(map[string]bool)
	for _, node := range live {
		if node.Authorized && node.QuotaRecovered {
			available[node.Row.RuntimeID] = true
		}
	}
	for id, exhausted := range c.ExhaustedRuntimes {
		if exhausted && id != recovered && !available[id] {
			blocked[id] = true
		}
	}
	c.ExhaustedRuntimes = blocked
}

func (c *Chain) selectRow(live []Candidate, obs Observation) {
	previous := c.State
	start := c.Cursor
	recovered := ""
	if obs.RecoveredGeneration != 0 {
		last := c.Attempts[len(c.Attempts)-1]
		if quotaFailure(last.Reason) {
			recovered = last.Row.RuntimeID
		}
	}
	c.observeQuota(live, recovered)
	if previous == "waiting" && len(c.Attempts) > 0 {
		last := c.Attempts[len(c.Attempts)-1]
		reason := last.Reason
		if quotaFailure(reason) && recovered == "" {
			c.ExhaustedRuntimes[last.Row.RuntimeID] = true
		}
		switch {
		case !c.RetryAt.IsZero():
			if obs.Now.Before(c.RetryAt) {
				return
			}
		case reason == "undelivered":
			count := 0
			for _, a := range c.Attempts {
				if a.RowIndex == start && a.Reason == "undelivered" {
					count++
				}
			}
			if count > maxReclaims {
				start++
			}
		case transientFailure(reason):
			// Neither an outage nor recovery grants a new retry budget.
			start++
		case reason != "unavailable":
			c.SawUnavailable = c.SawUnavailable || unavailableFor(reason, live[start])
			if !c.SawUnavailable && obs.RecoveredGeneration == 0 {
				start++
			}
		}
	}
	i, decision := selectAvailable(live, start, c.ExhaustedRuntimes)
	if (previous == "ready" || previous == "queued") && i != c.Cursor {
		c.Attempts[len(c.Attempts)-1].Reason = "unavailable"
	}
	if len(c.Attempts) == maxAttempts && (previous == "waiting" || i != c.Cursor) {
		c.State = "paused"
		c.SawUnavailable = false
		return
	}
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
			c.Attempts = append(c.Attempts, Attempt{Generation: len(c.Attempts) + 1, RowIndex: i, Row: c.Rows[i]})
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
	if len(c.Attempts) > maxAttempts {
		return false
	}
	seen := make(map[[2]string]bool)
	for _, row := range c.Rows {
		key := [2]string{row.RuntimeID, row.Model}
		if seen[key] {
			return false
		}
		seen[key] = true
	}
	if len(c.Attempts) == 0 {
		return c.Cursor == 0 && c.Retries == 0 && (c.State == "" || c.State == "waiting") && c.RetryAt.IsZero() && !c.SawUnavailable
	}
	// Reconstruct the retry budget so a stale counter cannot grant extra attempts.
	retries, reclaims := 0, 0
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
			if sameRow {
				reclaims++
				if reclaims > maxReclaims {
					return false
				}
			}
		case "unavailable":
			// A queue recheck does not spend a retry.
		default:
			switch failureAction(a.Reason, retries) {
			case "stop":
				return false
			case "advance":
				if sameRow && transientFailure(a.Reason) {
					return false
				}
			case "retry":
				retries++
			}
		}
		if !sameRow {
			retries, reclaims = 0, 0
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
		if last.Reason == "unavailable" || last.Reason == "undelivered" {
			return c.Retries == retries && !c.SawUnavailable
		}
		return c.Retries == retries && failureAction(last.Reason, retries) == "advance"
	}
	return c.Retries == retries && c.RetryAt.IsZero() && !c.SawUnavailable && (last.Reason == "" || c.State == "paused")
}
